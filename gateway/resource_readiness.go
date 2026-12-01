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

// detail 的含义随 state 而定。tool_unavailable 只清理由当前实现明确标为
// 启动代内有效的行；旧版本没记录来源的行按回收保护保留，等节点证明就绪。
const (
	bootReadinessDetail    = "boot_readiness"
	reclaimReadinessDetail = "reclaim_readiness"
)

// resetReadiness 在新的节点启动 ID 连上时清掉该设备的序号与启动代内故障。
// 同一次启动内的重连保留序号。回收判定和来源未知的旧行要等资源重新就绪。
func (g *Gateway) resetReadiness(device, bootID string) error {
	b := &g.readiness
	b.mu.Lock()
	defer b.mu.Unlock()
	if bootID != "" && b.boot[device] == bootID {
		return nil
	}
	if _, err := g.db.Exec(`DELETE FROM resource_states WHERE device = ? AND state = ? AND detail = ?`,
		device, lease.StateToolUnavail, bootReadinessDetail); err != nil {
		return err
	}
	prefix := device + "\x1f"
	for k := range b.seq {
		if strings.HasPrefix(k, prefix) {
			delete(b.seq, k)
		}
	}
	b.boot[device] = bootID
	return nil
}

// noteReadinessSeqLocked 记录并比较代际，调用方持有 readiness.mu 直到状态落库。
// seq<=0 只在尚未见过带序号的写入时放行（旧节点）。较新的回收结果挡住迟到的旧就绪帧。
func (b *readinessGate) noteReadinessSeqLocked(device, bootID, resource string, seq int64) bool {
	key := readinessKey(device, resource)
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
	detail := bootReadinessDetail
	if fromReclaim {
		detail = reclaimReadinessDetail
	}
	now := g.clock.Now().Unix()
	// 回收写入（fromReclaim=true）无条件覆盖 state/reason/detail：已有启动代
	// 故障行被升级为回收行（detail=reclaim_readiness），跨新启动代保留。
	_, err := db.Exec(
		`INSERT INTO resource_states(device, resource, state, reason, since, lease_id, detail, updated_at)
		 VALUES (?, ?, ?, ?, ?, '', ?, ?)
		 ON CONFLICT(device, resource) DO UPDATE SET
		   state = excluded.state,
		   reason = excluded.reason,
		   lease_id = excluded.lease_id,
		   detail = excluded.detail,
		   updated_at = excluded.updated_at,
		   since = CASE WHEN resource_states.state = ? AND resource_states.since != 0
		     THEN resource_states.since ELSE excluded.since END
		 WHERE ? OR resource_states.state = ?
		    OR (resource_states.state = ? AND resource_states.detail = ?)`,
		device, resource, lease.StateToolUnavail, reason, now, detail, now,
		lease.StateToolUnavail,
		fromReclaim, lease.StateAvailable, lease.StateToolUnavail, bootReadinessDetail,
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

// pendingReclaimReadiness 给 hello_ok 列出重连节点应探活的资源。
// 只发本次接纳的资源；网关拒绝的适配器不能靠自报就绪绕过声明检查。
func (g *Gateway) pendingReclaimReadiness(device string, accepted map[string]string) ([]proto.ResourceReadiness, error) {
	rows, err := g.db.Query(`SELECT resource FROM resource_states
		WHERE device = ? AND state = ? AND detail <> ? ORDER BY resource`,
		device, lease.StateToolUnavail, bootReadinessDetail)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []proto.ResourceReadiness
	for rows.Next() {
		var resource string
		if err := rows.Scan(&resource); err != nil {
			return nil, err
		}
		if _, ok := accepted[resource]; ok {
			out = append(out, proto.ResourceReadiness{Resource: resource})
		}
	}
	return out, rows.Err()
}

// applyResourceReadiness 只在 available 与 tool_unavailable 之间切换。
func (g *Gateway) applyResourceReadiness(device, bootID string, items []proto.ResourceReadiness) error {
	if len(items) == 0 {
		return nil
	}
	b := &g.readiness
	b.mu.Lock()
	defer b.mu.Unlock()
	if current, ok := b.boot[device]; ok && current != bootID {
		proto.Log("-", "-", device, "stale resource_readiness discarded boot_id="+bootID)
		return nil
	}
	for _, it := range items {
		if it.Resource == "" {
			continue
		}
		if !b.noteReadinessSeqLocked(device, bootID, it.Resource, it.Seq) {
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
	g.readiness.mu.Lock()
	defer g.readiness.mu.Unlock()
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
		if !g.readiness.noteReadinessSeqLocked(msg.Device, msg.BootID, resource, v.Seq) {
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
