package gateway

import (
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
	if reason == "" {
		reason = lease.StateToolUnavail
	}
	now := g.clock.Now().Unix()
	_, err := g.db.Exec(
		`INSERT INTO resource_states(device, resource, state, reason, since, lease_id, detail, updated_at)
		 VALUES (?, ?, ?, ?, ?, '', '', ?)
		 ON CONFLICT(device, resource) DO UPDATE SET
		   state = excluded.state,
		   reason = excluded.reason,
		   detail = excluded.detail,
		   updated_at = excluded.updated_at,
		   since = CASE WHEN resource_states.state = ? AND resource_states.since != 0
		     THEN resource_states.since ELSE excluded.since END
		 WHERE resource_states.state IN (?, ?)`,
		device, resource, lease.StateToolUnavail, reason, now, now,
		lease.StateToolUnavail,
		lease.StateToolUnavail, lease.StateAvailable,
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

func (g *Gateway) applyReclaimResourceStates(msg proto.WSMessage, resources []string, failed map[string]struct{}) {
	if len(msg.ResourceVerdicts) > 0 {
		g.applyVerdictList(msg, resources)
		return
	}
	g.applyLegacyFailedList(msg, resources, failed)
}

func (g *Gateway) applyLegacyFailedList(msg proto.WSMessage, resources []string, failed map[string]struct{}) {
	onlyIfDraining := msg.Op == proto.ReclaimRevalidate && msg.Status == proto.ReclaimQuarantine
	forceDesk := msg.Op == proto.ReclaimRestart || msg.Op == proto.ReclaimRevoke
	switch msg.Status {
	case proto.ReclaimDraining:
		for _, r := range msg.FailedResources {
			_ = g.writeQuarantined(msg.Device, r, quarantineReclaimFailed, msg.LeaseID, msg.Error, false)
		}
	case proto.ReclaimQuarantine:
		for _, r := range resources {
			_ = g.writeQuarantined(msg.Device, r, quarantineReclaimFailed, msg.LeaseID, msg.Error, onlyIfDraining)
		}
	case proto.ReclaimOK:
		for _, r := range resources {
			if _, ok := failed[r]; ok {
				proto.Log("-", msg.LeaseID, msg.Device, "reclaim failed resource="+r+" error="+msg.Error)
				_ = g.writeQuarantined(msg.Device, r, quarantineReclaimFailed, msg.LeaseID, msg.Error, false)
				continue
			}
			if forceDesk && lease.IsDesktop(r) {
				_ = g.writeQuarantined(msg.Device, r, msg.Op, msg.LeaseID, "", false)
				continue
			}
			g.restoreAfterReclaim(msg, r)
		}
	}
}

func (g *Gateway) applyVerdictList(msg proto.WSMessage, resources []string) {
	by := make(map[string]proto.ResourceVerdict, len(msg.ResourceVerdicts))
	for _, v := range msg.ResourceVerdicts {
		by[v.Resource] = v
	}
	onlyIfDraining := msg.Op == proto.ReclaimRevalidate && msg.Status == proto.ReclaimQuarantine
	forceDesk := msg.Op == proto.ReclaimRestart || msg.Op == proto.ReclaimRevoke
	for _, r := range resources {
		v, ok := by[r]
		if !ok {
			continue
		}
		if !g.noteReadinessSeq(msg.Device, msg.BootID, r, v.Seq) {
			proto.Log("-", msg.LeaseID, msg.Device, "stale reclaim_verdict discarded resource="+r)
			continue
		}
		detail := verdictDetail(v)
		if msg.Status == proto.ReclaimDraining {
			if v.Clean != proto.CleanProven {
				_ = g.writeQuarantined(msg.Device, r, quarantineReclaimFailed, msg.LeaseID, detail, false)
			}
			continue
		}
		if v.Clean != proto.CleanProven {
			proto.Log("-", msg.LeaseID, msg.Device, "reclaim failed_step="+v.FailedStep+" resource="+r+" "+v.Reason)
			_ = g.writeQuarantined(msg.Device, r, quarantineReclaimFailed, msg.LeaseID, detail, onlyIfDraining)
			continue
		}
		if forceDesk && lease.IsDesktop(r) {
			_ = g.writeQuarantined(msg.Device, r, msg.Op, msg.LeaseID, "", false)
			continue
		}
		if !v.Ready {
			proto.Log("-", msg.LeaseID, msg.Device, "reclaim failed_step="+v.FailedStep+" resource="+r+" "+v.Reason)
			// 回收结果可替换 draining/leased 行；就绪帧走 writeToolUnavailable
			// 的条件更新，不会清掉 quarantined。
			_ = g.clearResourceState(msg.Device, r)
			_ = g.writeToolUnavailable(msg.Device, r, v.Reason)
			continue
		}
		g.restoreAfterReclaim(msg, r)
	}
}

func (g *Gateway) restoreAfterReclaim(msg proto.WSMessage, resource string) {
	if msg.Op == proto.ReclaimRevalidate {
		if _, err := g.db.Exec(`DELETE FROM resource_states WHERE device = ? AND resource = ? AND state = ?`,
			msg.Device, resource, lease.StateDraining); err != nil {
			proto.Log("-", msg.LeaseID, msg.Device, "revalidate restore: "+err.Error())
		}
		return
	}
	if err := g.clearResourceState(msg.Device, resource); err != nil {
		proto.Log("-", msg.LeaseID, msg.Device, "reclaim restore: "+err.Error())
	}
}
