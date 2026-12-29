package gateway

import (
	"database/sql"
	"maps"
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

func clearBootReadiness(db sqlExecer, device string) error {
	_, err := db.Exec(`DELETE FROM resource_readiness WHERE device = ?`, device)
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

// A ready report removes the boot failure; only negative readiness is stored.
func (g *Gateway) persistBootUnavailable(db sqlExecer, device, resource, bootID, reason string) error {
	if reason == "" {
		reason = lease.StateToolUnavail
	}
	now := g.clock.Now().Unix()
	_, err := db.Exec(`INSERT INTO resource_readiness(device, resource, boot_id, ready, reason, since, updated_at)
		VALUES (?, ?, ?, 0, ?, ?, ?)
		ON CONFLICT(device, resource) DO UPDATE SET
		  boot_id = excluded.boot_id, ready = excluded.ready, reason = excluded.reason, updated_at = excluded.updated_at,
		  since = CASE WHEN resource_readiness.boot_id = excluded.boot_id AND resource_readiness.ready = 0
		    AND resource_readiness.since != 0 THEN resource_readiness.since ELSE excluded.since END`,
		device, resource, bootID, reason, now, now)
	if err != nil {
		proto.Log("-", "-", device, "readiness-write-failed "+err.Error())
	}
	return err
}

// A reclaim verdict supersedes the boot failure and survives a new node boot.
func (g *Gateway) persistReclaimUnavailable(tx *sql.Tx, device, resource, reason string) error {
	if reason == "" {
		reason = lease.StateToolUnavail
	}
	now := g.clock.Now().Unix()
	_, err := tx.Exec(`INSERT INTO resource_states(device, resource, state, reason, since, updated_at)
		VALUES (?, ?, ?, ?, COALESCE((SELECT NULLIF(since, 0) FROM resource_readiness
		  WHERE device = ? AND resource = ? AND ready = 0), ?), ?)
		ON CONFLICT(device, resource) DO UPDATE SET
		  state = excluded.state, reason = excluded.reason, lease_id = '', detail = '', reclaim_boot_id = '',
		  actor_possible = 1, updated_at = excluded.updated_at,
		  since = CASE WHEN resource_states.state = ? AND resource_states.since != 0
		    THEN resource_states.since ELSE excluded.since END`,
		device, resource, lease.StateToolUnavail, reason, device, resource, now, now, lease.StateToolUnavail)
	if err != nil {
		proto.Log("-", "-", device, "readiness-write-failed "+err.Error())
		return err
	}
	_, err = clearResourceReadiness(tx, device, resource)
	return err
}

func clearResourceReadiness(tx *sql.Tx, device, resource string) (bool, error) {
	res, err := tx.Exec(`DELETE FROM resource_readiness WHERE device = ? AND resource = ? AND ready = 0`, device, resource)
	if err != nil {
		proto.Log("-", "-", device, "readiness-write-failed "+err.Error())
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// 重连时重新提示仍未清除的故障（包括同启动代行）。如果 ready 写库失败，
// 网关断开会话，节点由这些持久行恢复追踪，而不是重发旧帧。
func pendingReadinessHints(tx *sql.Tx, device string, accepted map[string]string) ([]proto.ResourceReadiness, error) {
	rows, err := tx.Query(`SELECT resource FROM (`+projectedResourceStates+`)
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
func (g *Gateway) applyResourceReadiness(device, bootID string, items []proto.ResourceReadiness) (bool, error) {
	if len(items) == 0 {
		return false, nil
	}
	b := &g.readiness
	b.mu.Lock()
	defer b.mu.Unlock()
	if current, ok := b.boot[device]; ok && current != bootID {
		proto.Log("-", "-", device, "stale resource_readiness discarded boot_id="+bootID)
		return false, nil
	}
	tx, err := g.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	recovered, updates, err := g.persistResourceReadiness(tx, device, bootID, items, b.seq)
	if err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		proto.Log("-", "-", device, "readiness-write-failed "+err.Error())
		return false, err
	}
	maps.Copy(b.seq, updates)
	return recovered, nil
}

// Both status and hello publish sequence updates only after the transaction commits.
func (g *Gateway) persistResourceReadiness(tx *sql.Tx, device, bootID string, items []proto.ResourceReadiness, seq map[string]int64) (bool, map[string]int64, error) {
	recovered := false
	updates := make(map[string]int64, len(items))
	for _, it := range items {
		if it.Resource == "" {
			continue
		}
		key := readinessKey(device, it.Resource)
		if !validReadinessSeq(max(seq[key], updates[key]), it.Seq) {
			proto.Log("-", "-", device, "stale resource_readiness discarded resource="+it.Resource)
			continue
		}
		// Freeze sequences during reclaim/quarantine so telemetry cannot supersede a verified reclaim verdict.
		var state string
		err := tx.QueryRow(`SELECT state FROM resource_states WHERE device = ? AND resource = ?`, device, it.Resource).Scan(&state)
		if err != nil && err != sql.ErrNoRows {
			return false, nil, err
		}
		if state == lease.StateDraining || state == lease.StateQuarantined {
			proto.Log("-", "-", device, "readiness seq held resource="+it.Resource+" state="+state)
			continue
		}
		if it.Ready {
			cleared, err := clearResourceReadiness(tx, device, it.Resource)
			if err != nil {
				return false, nil, err
			}
			recovered = recovered || cleared
			// A positive probe also resolves a persistent reclaim health failure.
			if state == lease.StateToolUnavail {
				if _, err := tx.Exec(`DELETE FROM resource_states WHERE device = ? AND resource = ? AND state = ?`,
					device, it.Resource, lease.StateToolUnavail); err != nil {
					proto.Log("-", "-", device, "readiness-write-failed "+err.Error())
					return false, nil, err
				}
				recovered = true
			}
		} else if err := g.persistBootUnavailable(tx, device, it.Resource, bootID, it.Reason); err != nil {
			return false, nil, err
		}
		if it.Seq > 0 {
			updates[key] = it.Seq
		}
	}
	return recovered, updates, nil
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
			return false, g.persistQuarantine(tx, msg.Device, resource, quarantineReclaimFailed, msg.LeaseID, msg.Error, "", onlyIfDraining, nil)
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
			return false, g.persistQuarantine(tx, msg.Device, resource, quarantineReclaimFailed, msg.LeaseID, verdictDetail(v), bootID, onlyIfDraining, v.ActorPossible)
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
		return false, g.persistQuarantine(tx, msg.Device, resource, reason, msg.LeaseID, "", "", msg.Op == proto.ReclaimRevalidate, nil)
	}
	if v, ok := verdicts[resource]; ok && !v.Ready {
		proto.Log("-", msg.LeaseID, msg.Device, "reclaim failed_step="+v.FailedStep+" resource="+resource+" "+v.Reason)
		if err := g.persistReclaimUnavailable(tx, msg.Device, resource, v.Reason); err != nil {
			return false, err
		}
		if msg.LeaseID != "" {
			return false, finishResourceOccupancy(tx, msg.LeaseID, msg.Device, resource, g.clock.Now().Unix())
		}
		return false, nil
	}
	return true, nil
}
