package gateway

import (
	"database/sql"
	"errors"
	"slices"
	"time"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// insertLeaseResource 只把独占资源的唯一约束冲突映射为 BUSY；共享资源无设备级占用约束。
func insertLeaseResource(tx *sql.Tx, l *lease.Lease, resource string) error {
	_, err := tx.Exec(`INSERT INTO lease_resources(lease_id, device, resource) VALUES (?, ?, ?)`, l.ID, l.Device, resource)
	var dbErr *sqlite.Error
	if !lease.IsCompanion(resource) && errors.As(err, &dbErr) && dbErr.Code() == sqlite3.SQLITE_CONSTRAINT_UNIQUE {
		return proto.NewError(proto.BUSY, "resource "+resource+" is occupied")
	}
	return err
}

// updateReclaim 原子结束持有者租约、记录整租待回收并重锚产物保留期。
// 不解除任何资源占用。调用方在 g.mu 内写入，或在启动恢复阶段调用。
func (g *Gateway) updateReclaim(l *lease.Lease) error {
	tx, err := g.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := persistReclaim(tx, l); err != nil {
		return err
	}
	return tx.Commit()
}

func reclaimEndReason(reason string) string {
	if reason == lease.ReclaimOffline {
		return proto.ReclaimRelease // 离线影响清理时机，不改变主动归还的事实。
	}
	return reason
}

func persistReclaim(tx *sql.Tx, l *lease.Lease) error {
	at := l.ReclaimPendingAt.Unix()
	endReason := reclaimEndReason(l.ReclaimReason)
	if _, err := tx.Exec(`UPDATE leases SET end_reason = CASE WHEN released_at IS NULL THEN ? ELSE end_reason END,
		released_at = COALESCE(released_at, ?), reclaim_pending_at = ?, reclaim_reason = ? WHERE id = ?`,
		endReason, at, at, l.ReclaimReason, l.ID); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE lease_resources SET holder_released_at = COALESCE(holder_released_at, ?)
		WHERE lease_id = ? AND released_at IS NULL`, at, l.ID); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE files SET expire_at = ? WHERE lease_id = ? AND kind IN ('output', 'result')`,
		at+int64(proto.ArtifactRetention/time.Second), l.ID); err != nil {
		return err
	}
	return nil
}

// relinquishResource 共用部分归还与节点报告丢失的持久化边界。
// 若是最后一项，走全量回收，由节点同时清理租约级进程与目录。
func (g *Gateway) relinquishResource(now time.Time, l *lease.Lease, resource, reason string) (*lease.Lease, error) {
	out, last, err := lease.ReleaseResource(now, l, resource)
	if err != nil {
		return nil, err
	}
	if out == l {
		return out, nil // 已放手；不改写时间、原原因或占用，调用方仍可启动待回收。
	}
	if last {
		out = lease.MarkReclaimPending(now, out, reason)
		return out, g.updateReclaim(out)
	}
	_, err = g.db.Exec(`UPDATE lease_resources SET holder_released_at = ?, reclaim_reason = ?
		WHERE lease_id = ? AND resource = ? AND holder_released_at IS NULL AND released_at IS NULL`,
		now.Unix(), reason, l.ID, resource)
	return out, err
}

func reclaimPendingResource(r lease.ResourceHeld) bool {
	return r.HolderReleasedAt != nil && r.ReleasedAt == nil
}

// finishResourceOccupancy 是唯一解除资源占用的运行时写端。
// 仅在清洁已证明且状态已落库后调用，限制为原租约中已放手的行。
// 普通回收/clear 由 g.mu 串行化，自愈也在自身审计事务中复用。
// 解除占用的同时清空伴随资源的回收失败终态（0409）：admin clear 重清
// 验证通过后 released_at 落库、reclaim_failed_at/reclaim_error 归零，
// removeDevice 与 approveReplacementPairing 恢复畅通（#449 A1）。
type sqlExecer interface {
	Exec(string, ...any) (sql.Result, error)
}

func finishResourceOccupancy(db sqlExecer, leaseID, device, resource string, at int64) error {
	if db, ok := db.(*sql.DB); ok {
		tx, err := db.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := finishResourceOccupancy(tx, leaseID, device, resource, at); err != nil {
			return err
		}
		return tx.Commit()
	}
	if _, ok := db.(*sql.Tx); !ok {
		return errors.New("finish resource occupancy requires a database or transaction")
	}
	result, err := db.Exec(`UPDATE lease_resources SET released_at = ?,
		reclaim_failed_at = NULL, reclaim_error = '', reclaim_boot_id = ''
		WHERE lease_id = ? AND device = ? AND resource = ? AND holder_released_at IS NOT NULL AND released_at IS NULL`,
		at, leaseID, device, resource)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	_, err = db.Exec(`UPDATE reclaim_stuck_calls SET settled_at = ?
		WHERE lease_id = ? AND resource = ? AND settled_at IS NULL`, at, leaseID, resource)
	return err
}

// 隔离是回收终态，但不是占用终态。隔离行保留占用，clear/自愈仍可核对其归属。
func (g *Gateway) clearCompletedReclaim(leaseID string) error {
	return clearCompletedReclaimOn(g.db, leaseID)
}

// clearCompletedReclaimOn 在传入的执行器（g.db 或调用方事务）上把全部待回收
// 资源已到终态的租约的 reclaim_pending_at 清零。终态有三类：独占资源的
// quarantined（设备级 resource_states）、伴随资源的 reclaim_failed_at 非空
// （租约级，0409）、占用已解除（released_at 非空）。
func clearCompletedReclaimOn(db sqlExecer, leaseID string) error {
	_, err := db.Exec(`UPDATE leases SET end_reason = CASE
			WHEN end_reason IN ('', 'unknown') AND reclaim_reason != '' THEN
				CASE WHEN reclaim_reason = ? THEN ? ELSE reclaim_reason END
			ELSE end_reason END, reclaim_pending_at = NULL, reclaim_reason = ''
		WHERE id = ? AND reclaim_pending_at IS NOT NULL AND NOT EXISTS (
			SELECT 1 FROM lease_resources r LEFT JOIN resource_states s
			ON s.device = r.device AND s.resource = r.resource AND s.lease_id = r.lease_id AND s.state = ?
			WHERE r.lease_id = leases.id AND r.holder_released_at IS NOT NULL AND r.released_at IS NULL
			AND r.reclaim_failed_at IS NULL
			AND s.state IS NULL
		)`, lease.ReclaimOffline, reclaimEndReason(lease.ReclaimOffline), leaseID, lease.StateQuarantined)
	return err
}

// persistCompanionReclaimFailed 把伴随资源的回收失败终态写进租约级行
// （#449 A1）：reclaim_failed_at 非空即回收终态，占用保留到 admin clear
// 验证通过。不写设备级 resource_states：共享的 fs 不能独占 (device, resource)
// 主键，否则阻塞其他租约申请/使用。写完尝试清 reclaim_pending_at（同事务），
// 让缺 reason 分支不再依赖下一轮对账。调用方必须持有 g.mu（普通回收/clear
// 路径）或在自身事务内（applyReclaimResourceStates）。
func persistCompanionReclaimFailed(db sqlExecer, leaseID, device, resource, detail, bootID string, at int64) error {
	if leaseID == "" {
		return proto.NewError(proto.INTERNAL, "companion reclaim failure requires lease_id")
	}
	res, err := db.Exec(`UPDATE lease_resources SET reclaim_failed_at = ?, reclaim_error = ?, reclaim_boot_id = ?
		WHERE lease_id = ? AND device = ? AND resource = ? AND holder_released_at IS NOT NULL AND released_at IS NULL`,
		at, truncateQuarantineDetail(detail), bootID, leaseID, device, resource)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return proto.NewError(proto.INTERNAL, "companion reclaim failure row not pending: lease="+leaseID+" resource="+resource)
	}
	return clearCompletedReclaimOn(db, leaseID)
}

// failedCompanionReclaims 返回设备上处于回收失败终态的伴随资源占用行
// （admin clear 的恢复目标）。这些行不在设备级 resource_states，只能从这里找。
func (g *Gateway) failedCompanionReclaims(device string) ([]clearTarget, error) {
	rows, err := g.db.Query(`SELECT lease_id, resource FROM lease_resources
		WHERE device = ? AND reclaim_failed_at IS NOT NULL AND released_at IS NULL
		ORDER BY lease_id, resource`, device)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []clearTarget
	for rows.Next() {
		var t clearTarget
		if err := rows.Scan(&t.leaseID, &t.resource); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// reactivateLeaseResource 重激活本租约已回收完成的资源行（#449 A2）：行仍在
// （PRIMARY KEY lease_id+resource），直接 INSERT 撞主键报 500。独占资源重激活
// 撞 lease_resources_active 唯一索引（并发已被他租约占用）时与
// insertLeaseResource 同语义映射 BUSY；没有已释放行时回落到插入新行。
func reactivateLeaseResource(tx *sql.Tx, l *lease.Lease, resource string) error {
	res, err := tx.Exec(`UPDATE lease_resources SET holder_released_at = NULL, released_at = NULL,
		reclaim_reason = '', reclaim_failed_at = NULL, reclaim_error = '', reclaim_boot_id = ''
		WHERE lease_id = ? AND device = ? AND resource = ? AND released_at IS NOT NULL`,
		l.ID, l.Device, resource)
	var dbErr *sqlite.Error
	if !lease.IsCompanion(resource) && errors.As(err, &dbErr) && dbErr.Code() == sqlite3.SQLITE_CONSTRAINT_UNIQUE {
		return proto.NewError(proto.BUSY, "resource "+resource+" is occupied")
	}
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	return insertLeaseResource(tx, l, resource)
}

// commitReclaimResultLocked 收敛已核对在飞身份且仍待回收的资源。整租回执的
// Resources 为 nil，实际范围由登记的 ReclaimID 还原，不能回收历史已释放行。
// complete 表示全部目标已到终态（占用解除或隔离，full 路径另含租约待回收
// 标记被清）：回收完成日志以它为准，资源仍留在 draining 时不得报 reclaim ok
// （#449 A6）。
func (g *Gateway) commitReclaimResultLocked(msg proto.WSMessage, failed map[string]struct{}) (reason string, advance, complete bool, granted []*lease.Lease, err error) {
	l, err := g.getLease(msg.LeaseID)
	if err != nil || l.Device != msg.Device {
		return "", false, false, nil, err
	}
	full := len(msg.Resources) == 0
	var targets []string
	reason = msg.Op
	for _, r := range l.Resources {
		if !reclaimPendingResource(r) {
			continue
		}
		key := r.Name
		if lease.IsCompanion(key) {
			key = companionReclaimKey(key, msg.ReclaimID)
		}
		if g.reclaimInFlight[msg.Device][key] != msg.ReclaimID || (!full && !slices.Contains(msg.Resources, r.Name)) {
			continue
		}
		targets = append(targets, r.Name)
		if reason == "" && !full {
			reason = r.ReclaimReason
		}
	}
	if len(targets) == 0 {
		return "", false, false, nil, nil
	}
	if reason == "" {
		reason = l.ReclaimReason
	}
	if reason == "" || full && l.ReclaimReason == "" {
		for _, resource := range targets {
			if err := g.writeQuarantined(msg.Device, resource, quarantineReasonMissing, msg.LeaseID, "", false); err != nil {
				return "", false, false, nil, err
			}
		}
		return "", false, false, nil, nil
	}
	msg.Op = reason
	granted, err = g.applyReclaimResourceStates(msg, targets, failed)
	if err != nil {
		return "", false, false, granted, err
	}
	if full {
		if err := g.clearCompletedReclaim(l.ID); err != nil {
			return reason, false, false, granted, err
		}
		// 清理后回读租约：reclaim_pending_at 已清 ⟺ 全部待回收资源已到终态；
		// 有资源残留 draining（如判定被更新帧否决）时租约仍待回收，返回
		// complete=false 由日志如实报告。
		var pending sql.NullInt64
		if err := g.db.QueryRow(`SELECT reclaim_pending_at FROM leases WHERE id = ?`, l.ID).Scan(&pending); err != nil {
			return reason, false, false, granted, err
		}
		return reason, false, !pending.Valid, granted, nil
	}
	// 只有本次部分回收已达终态才推进同租约的下一个待回收资源。
	// 若本次还没证明清洁（例如 draining 或过时 verdict），不自行重发。
	// reclaim_failed_at 非空是伴随资源的回收失败终态（0409），与隔离对称。
	for _, resource := range targets {
		var settled bool
		if err := g.db.QueryRow(`SELECT r.released_at IS NOT NULL OR r.reclaim_failed_at IS NOT NULL OR EXISTS (
			SELECT 1 FROM resource_states s WHERE s.device = r.device AND s.resource = r.resource
			AND s.lease_id = r.lease_id AND s.state = ? AND s.reason != ?)
			FROM lease_resources r WHERE r.lease_id = ? AND r.resource = ?`,
			lease.StateQuarantined, quarantineReasonMissing, l.ID, resource).Scan(&settled); err != nil {
			return "", false, false, granted, err
		}
		if !settled {
			return reason, false, false, granted, nil
		}
	}
	return reason, true, true, granted, nil
}
