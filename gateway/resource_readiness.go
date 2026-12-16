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

// readinessStore 是 persistResourceReadiness 的落库端：状态帧传 *sql.DB，
// hello 事务传 *sql.Tx，两者都满足 Exec 与 QueryRow。
type readinessStore interface {
	sqlExecer
	QueryRow(query string, args ...any) *sql.Row
}

// detail 的含义随 state 而定。tool_unavailable 只清理由当前实现明确标为
// 启动代内有效的行；旧版本没记录来源的行按回收保护保留，等节点证明就绪。
const (
	bootReadinessDetail    = "boot_readiness"
	reclaimReadinessDetail = "reclaim_readiness"
)

func clearBootReadiness(db sqlExecer, device string) error {
	_, err := db.Exec(`DELETE FROM resource_states WHERE device = ? AND state = ? AND detail = ?`,
		device, lease.StateToolUnavail, bootReadinessDetail)
	return err
}

// publishHelloReadinessLocked 只在 hello 事务提交后更新内存启动代和序号。
func (b *readinessGate) publishHelloReadinessLocked(device, bootID string, sameBoot bool, seq map[string]int64) {
	if !sameBoot {
		prefix := device + "\x1f"
		for k := range b.seq {
			if strings.HasPrefix(k, prefix) {
				delete(b.seq, k)
			}
		}
	}
	b.boot[device] = bootID
	for k, v := range seq {
		b.seq[k] = v
	}
}

func validReadinessSeq(cur, seq int64) bool {
	return seq > cur || seq <= 0 && cur == 0
}

// noteReadinessSeqLocked 记录并比较代际，调用方持有 readiness.mu 直到状态落库。
// seq<=0 只在尚未见过带序号的写入时放行（旧节点）。较新的回收结果挡住迟到的旧就绪帧。
func (b *readinessGate) noteReadinessSeqLocked(device, bootID, resource string, seq int64) bool {
	key := readinessKey(device, resource)
	if bootID != "" && b.boot[device] != "" && bootID != b.boot[device] {
		return false
	}
	if !validReadinessSeq(b.seq[key], seq) {
		return false
	}
	if seq > 0 {
		b.seq[key] = seq
	}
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

func clearToolUnavailable(db sqlExecer, device, resource string) error {
	_, err := db.Exec(
		`DELETE FROM resource_states WHERE device = ? AND resource = ? AND state = ?`,
		device, resource, lease.StateToolUnavail,
	)
	if err != nil {
		proto.Log("-", "-", device, "readiness-write-failed "+err.Error())
	}
	return err
}

// 重连时重新提示仍未清除的故障（包括同启动代行）。如果 ready 写库失败，
// 网关断开会话，节点由这些持久行恢复追踪，而不是重发旧帧。
func pendingReadinessHints(tx *sql.Tx, device string, accepted map[string]string) ([]proto.ResourceReadiness, error) {
	rows, err := tx.Query(`SELECT resource FROM resource_states
		WHERE device = ? AND state = ? ORDER BY resource`, device, lease.StateToolUnavail)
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
func (g *Gateway) applyResourceReadiness(device, bootID string, items []proto.ResourceReadiness, restored ...*bool) error {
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
	changed, err := g.persistResourceReadinessChanged(g.db, device, items, b.seq)
	if len(restored) > 0 {
		*restored[0] = changed
	}
	return err
}

// persistResourceReadiness 给状态帧和 hello 事务共用。变更写入成功或状态未变时接受序号；
// hello 传入私有序号表，事务失败时不会对已登记会话产生影响。
func (g *Gateway) persistResourceReadiness(db readinessStore, device string, items []proto.ResourceReadiness, seq map[string]int64) error {
	_, err := g.persistResourceReadinessChanged(db, device, items, seq)
	return err
}

func (g *Gateway) persistResourceReadinessChanged(db readinessStore, device string, items []proto.ResourceReadiness, seq map[string]int64) (bool, error) {
	restored := false
	for _, it := range items {
		if it.Resource == "" {
			continue
		}
		key := readinessKey(device, it.Resource)
		if !validReadinessSeq(seq[key], it.Seq) {
			proto.Log("-", "-", device, "stale resource_readiness discarded resource="+it.Resource)
			continue
		}
		// draining/quarantined 行对普通就绪写入免疫（clear 与 persist 的 WHERE
		// 都不命中，普通帧改不动它们）。受保护的帧不得推进序号：否则
		// 回收在飞期间穿插的普通状态帧会把稍后到达、序号更小的已核验 ReclaimID
		// 清洁判定当作过期帧丢弃，资源卡死 draining（#449 A6）。
		var state, reason, detail string
		err := db.QueryRow(`SELECT state, reason, detail FROM resource_states WHERE device = ? AND resource = ?`, device, it.Resource).Scan(&state, &reason, &detail)
		hasRow := err == nil
		if err != nil && err != sql.ErrNoRows {
			return false, err
		}
		if hasRow && (state == lease.StateDraining || state == lease.StateQuarantined) {
			continue
		}
		wantReason := it.Reason
		if wantReason == "" {
			wantReason = lease.StateToolUnavail
		}
		unchanged := it.Ready && (!hasRow || state == lease.StateAvailable) || !it.Ready && hasRow && state == lease.StateToolUnavail && reason == wantReason
		if unchanged {
			if it.Seq > 0 {
				seq[key] = it.Seq
			}
			continue
		}
		if it.Ready {
			if err := clearToolUnavailable(db, device, it.Resource); err != nil {
				return false, err
			}
			restored = hasRow && state == lease.StateToolUnavail || restored
		} else if hasRow && state == lease.StateToolUnavail && detail == reclaimReadinessDetail {
			_, err := db.Exec(`UPDATE resource_states SET reason = ?, updated_at = ? WHERE device = ? AND resource = ?`, wantReason, g.clock.Now().Unix(), device, it.Resource)
			if err != nil {
				return false, err
			}
		} else if err := g.persistToolUnavailable(db, device, it.Resource, it.Reason, false); err != nil {
			return false, err
		}
		if it.Seq > 0 {
			seq[key] = it.Seq
		}
	}
	return restored, nil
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

// reclaimDisposition 决定清洁已证明的桌面是隔离还是恢复。clear 是明确放行，不查原因。
//
// 原因取第一个已知值，空串未知；end_reason 的 unknown 也未知（0407 把已结束租约一律写成 unknown）：
//  1. lease_resources.reclaim_reason：只在该资源单独归还时写入（relinquishResource），
//     重激活时清空（reactivateLeaseResource）。released_at 不改变它的含义，占用解除后仍有效。
//  2. leases.end_reason：租约首次结束时写入（persistReclaim，仅 released_at 仍为空）。
//  3. leases.reclaim_reason：进入待回收时写入（persistReclaim），全部资源到终态才清空
//     （clearCompletedReclaim）。0407 之前待回收的 revoke/restart 仍留在这里。
//  4. op：以上都未知时用本次消息的操作。节点回执会把命令 Reason 拷进 Op。
//
// revoke / restart 隔离桌面，其余恢复。
func reclaimDisposition(tx *sql.Tx, device, leaseID, resource, op string) (string, error) {
	if op == "clear" || leaseID == "" || !lease.IsDesktop(resource) {
		return "", nil
	}
	var resourceReason, endReason, leaseReason string
	err := tx.QueryRow(`SELECT r.reclaim_reason, l.end_reason, l.reclaim_reason
		FROM lease_resources r JOIN leases l ON l.id = r.lease_id
		WHERE r.lease_id = ? AND r.device = ? AND r.resource = ?`,
		leaseID, device, resource).Scan(&resourceReason, &endReason, &leaseReason)
	if err != nil {
		return "", err
	}
	reason := op
	switch {
	case resourceReason != "":
		reason = resourceReason
	case endReason != "" && endReason != "unknown":
		reason = endReason
	case leaseReason != "":
		reason = leaseReason
	}
	if reason == proto.ReclaimRevoke || reason == proto.ReclaimRestart {
		return reason, nil
	}
	return "", nil
}

func (g *Gateway) applyReclaimResourceState(tx *sql.Tx, msg proto.WSMessage, resource string, verdicts map[string]proto.ResourceVerdict, failed map[string]struct{}) (bool, error) {
	onlyIfDraining := msg.Op == proto.ReclaimRevalidate && msg.Status == proto.ReclaimQuarantine
	if msg.Op == proto.ReclaimRevalidate {
		var currentLease string
		err := tx.QueryRow(`SELECT lease_id FROM resource_states WHERE device = ? AND resource = ? AND state = ?`, msg.Device, resource, lease.StateDraining).Scan(&currentLease)
		if err == sql.ErrNoRows || err == nil && currentLease != "" && currentLease != msg.LeaseID {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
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
	reason, err := reclaimDisposition(tx, msg.Device, msg.LeaseID, resource, msg.Op)
	if err != nil {
		return false, err
	}
	if reason != "" {
		proto.Log("-", msg.LeaseID, msg.Device, "reclaim-disposition-quarantined resource="+resource+" reason="+reason)
		return false, g.persistQuarantine(tx, msg.Device, resource, reason, msg.LeaseID, "", "", msg.Op == proto.ReclaimRevalidate)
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
