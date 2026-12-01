package gateway

import (
	"database/sql"
	"strings"
	"sync"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

type readinessGate struct {
	mu   sync.Mutex
	boot map[string]string
	seq  map[string]int64
}

func readinessKey(device, resource string) string {
	return device + "\x1f" + resource
}

// resetReadiness 在新的节点启动 ID 连上时清掉该设备的序号。同一次启动内
// 的重连保留序号。序号只在同一次节点启动内比较。
// 跨启动恢复由网关负责：资源级 tool_unavailable 只在清洁已证明时写入，
// 新启动 ID 连上时条件删除该设备全部 tool_unavailable 行是安全的；绝不
// 动 quarantined / draining。若工具仍然坏着，下一次调用会返回
// TOOL_UNAVAILABLE，回收时会重新判定。
func (g *Gateway) resetReadiness(device, bootID string) {
	b := &g.readiness
	b.mu.Lock()
	if bootID != "" && b.boot[device] == bootID {
		b.mu.Unlock()
		return
	}
	prefix := device + "\x1f"
	for k := range b.seq {
		if strings.HasPrefix(k, prefix) {
			delete(b.seq, k)
		}
	}
	b.boot[device] = bootID
	b.mu.Unlock()
	if _, err := g.db.Exec(`DELETE FROM resource_states WHERE device = ? AND state = ?`,
		device, lease.StateToolUnavail); err != nil {
		proto.Log("-", "-", device, "readiness boot reset: "+err.Error())
	}
}

// noteReadinessSeq 记录并比较代际。seq<=0 只在尚未见过带序号的写入时放行
// （旧节点）。bootID 与当前启动不一致的帧直接丢弃。较新的回收结果挡住
// 迟到的旧就绪帧。
func (g *Gateway) noteReadinessSeq(device, bootID, resource string, seq int64) bool {
	b := &g.readiness
	key := readinessKey(device, resource)
	b.mu.Lock()
	defer b.mu.Unlock()
	if bootID != "" && b.boot[device] != "" && bootID != b.boot[device] {
		return false
	}
	cur := b.seq[key]
	if seq <= 0 {
		return cur == 0
	}
	if seq <= cur {
		return false
	}
	b.seq[key] = seq
	return true
}

func verdictDetail(v proto.ResourceVerdict) string {
	if v.FailedStep == "" {
		return v.Reason
	}
	if v.Reason == "" {
		return v.FailedStep
	}
	return v.FailedStep + ": " + v.Reason
}

func (g *Gateway) writeToolUnavailable(device, resource, reason string) error {
	return g.persistToolUnavailable(g.db, device, resource, reason, false)
}

func (g *Gateway) persistToolUnavailable(db sqlExecer, device, resource, reason string, fromReclaim bool) error {
	if reason == "" {
		reason = lease.StateToolUnavail
	}
	now := g.clock.Now().Unix()
	_, err := db.Exec(
		`INSERT INTO resource_states(device, resource, state, reason, since, lease_id, detail, updated_at)
		 VALUES (?, ?, ?, ?, ?, '', '', ?)
		 ON CONFLICT(device, resource) DO UPDATE SET
		   state = excluded.state,
		   reason = excluded.reason,
		   lease_id = excluded.lease_id,
		   detail = excluded.detail,
		   updated_at = excluded.updated_at,
		   since = CASE WHEN resource_states.state = ? AND resource_states.since != 0
		     THEN resource_states.since ELSE excluded.since END
		 WHERE resource_states.state IN (?, ?) OR ?`,
		device, resource, lease.StateToolUnavail, reason, now, now,
		lease.StateToolUnavail,
		lease.StateToolUnavail, lease.StateAvailable, fromReclaim,
	)
	if err != nil {
		proto.Log("-", "-", device, "readiness-write-failed "+err.Error())
	}
	return err
}

func (g *Gateway) clearToolUnavailable(device, resource string) error {
	_, err := g.db.Exec(
		`DELETE FROM resource_states WHERE device = ? AND resource = ? AND state = ?`,
		device, resource, lease.StateToolUnavail,
	)
	if err != nil {
		proto.Log("-", "-", device, "readiness-write-failed "+err.Error())
	}
	return err
}

// applyResourceReadiness 只在 available 与 tool_unavailable 之间切换。
func (g *Gateway) applyResourceReadiness(device, bootID string, items []proto.ResourceReadiness) error {
	for _, it := range items {
		if it.Resource == "" {
			continue
		}
		if !g.noteReadinessSeq(device, bootID, it.Resource, it.Seq) {
			proto.Log("-", "-", device, "stale resource_readiness discarded resource="+it.Resource)
			continue
		}
		if it.Ready {
			if err := g.clearToolUnavailable(device, it.Resource); err != nil {
				return err
			}
			continue
		}
		if err := g.writeToolUnavailable(device, it.Resource, it.Reason); err != nil {
			return err
		}
	}
	return nil
}

func (g *Gateway) applyReclaimResourceStates(msg proto.WSMessage, resources []string, failed map[string]struct{}) ([]*lease.Lease, error) {
	switch msg.Status {
	case proto.ReclaimOK, proto.ReclaimQuarantine, proto.ReclaimDraining:
	default:
		return nil, proto.NewError(proto.BAD_REQUEST, "unknown reclaim status "+msg.Status)
	}
	tx, err := g.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	by := make(map[string]proto.ResourceVerdict, len(msg.ResourceVerdicts))
	for _, v := range msg.ResourceVerdicts {
		by[v.Resource] = v
	}
	var ready []string
	for _, r := range resources {
		restore, err := g.applyReclaimResourceState(tx, msg, r, by, failed)
		if err != nil {
			return nil, err
		}
		if restore {
			ready = append(ready, r)
		}
	}
	requiredState := ""
	if msg.Op == proto.ReclaimRevalidate {
		requiredState = lease.StateDraining
	}
	return g.restoreResourcesLocked(tx, msg.Device, msg.LeaseID, requiredState, ready)
}

func (g *Gateway) applyReclaimResourceState(tx *sql.Tx, msg proto.WSMessage, resource string, verdicts map[string]proto.ResourceVerdict, failed map[string]struct{}) (bool, error) {
	onlyIfDraining := msg.Op == proto.ReclaimRevalidate && msg.Status == proto.ReclaimQuarantine
	forceDesk := (msg.Op == proto.ReclaimRestart || msg.Op == proto.ReclaimRevoke) && lease.IsDesktop(resource)
	_, failedResource := failed[resource]
	if len(verdicts) == 0 {
		if failedResource || msg.Status == proto.ReclaimQuarantine {
			if failedResource && msg.Status == proto.ReclaimOK {
				proto.Log("-", msg.LeaseID, msg.Device, "reclaim failed resource="+resource+" error="+msg.Error)
			}
			return false, g.persistQuarantine(tx, msg.Device, resource, quarantineReclaimFailed, msg.LeaseID, msg.Error, "", onlyIfDraining)
		}
	} else {
		v, ok := verdicts[resource]
		if !ok {
			return false, nil
		}
		if !g.noteReadinessSeq(msg.Device, msg.BootID, resource, v.Seq) {
			proto.Log("-", msg.LeaseID, msg.Device, "stale reclaim_verdict discarded resource="+resource)
			return false, nil
		}
		if v.Clean != proto.CleanProven {
			proto.Log("-", msg.LeaseID, msg.Device, "reclaim failed_step="+v.FailedStep+" resource="+resource+" "+v.Reason)
			bootID := ""
			if v.FailedStep == proto.ReclaimStepInflight {
				bootID = msg.BootID
			}
			return false, g.persistQuarantine(tx, msg.Device, resource, quarantineReclaimFailed, msg.LeaseID, verdictDetail(v), bootID, onlyIfDraining)
		}
	}
	if msg.Status == proto.ReclaimDraining {
		// 只健康检查尚未通过：保留占用，设备恢复时走重验而非重复初次回收。
		if msg.Op != proto.ReclaimRevalidate && msg.Op != "clear" && !lease.IsCompanion(resource) {
			_, err := tx.Exec(`UPDATE resource_states SET reason = ?, lease_id = ?
				WHERE device = ? AND resource = ? AND state = ?`, drainWaitingHealth, msg.LeaseID, msg.Device, resource, lease.StateDraining)
			return false, err
		}
		return false, nil
	}
	if forceDesk {
		return false, g.persistQuarantine(tx, msg.Device, resource, msg.Op, msg.LeaseID, "", "", false)
	}
	if v, ok := verdicts[resource]; ok && !v.Ready {
		proto.Log("-", msg.LeaseID, msg.Device, "reclaim failed_step="+v.FailedStep+" resource="+resource+" "+v.Reason)
		if err := g.persistToolUnavailable(tx, msg.Device, resource, v.Reason, true); err != nil {
			return false, err
		}
		if msg.LeaseID != "" {
			return false, finishResourceOccupancy(tx, msg.LeaseID, msg.Device, resource, g.clock.Now().Unix())
		}
		return false, nil
	}
	return true, nil
}
