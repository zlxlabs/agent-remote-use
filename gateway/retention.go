package gateway

import (
	"sync"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// AuditRetention 是审计记录保留期（设计 docs/designs/agent-remote-use.md:181）。
const AuditRetention = 90 * 24 * time.Hour

// retentionSweepTestHook 仅供包内测试观察完整 sweep；默认 nil，不改变生产行为。
var retentionSweepTestHookMu sync.RWMutex
var retentionSweepTestHook func(*Gateway)

// retentionSweep 删除过期文件（磁盘字节与行），并按两档处理调用行：
// 租约结束后 7 天清空结果列，90 天删除整行。
// 由现有 sweeper 每拍调用；单文件删除失败（如 Windows 占用）记日志并留给下一周期，不另做重试。
func (g *Gateway) retentionSweep(now time.Time) {
	if _, err := g.cleanupExpiredFiles(now); err != nil {
		proto.Log("-", "-", "-", "retention_sweep files: "+err.Error())
	}
	if _, err := g.cleanupExpiredCalls(now); err != nil {
		proto.Log("-", "-", "-", "retention_sweep calls: "+err.Error())
	}
	retentionSweepTestHookMu.RLock()
	hook := retentionSweepTestHook
	retentionSweepTestHookMu.RUnlock()
	if hook != nil {
		hook(g)
	}
}

// cleanupExpiredCalls 按设计两档处理已归还租约上的调用行：
// 7 天清空 result（结果投影 / result_file 展开的唯一载体）；
// 90 天删除整行（审计列随行消失）。未归还租约不动。
func (g *Gateway) cleanupExpiredCalls(now time.Time) (int, error) {
	resultCutoff := now.Add(-proto.ArtifactRetention).Unix()
	if _, err := g.db.Exec(
		`UPDATE calls SET result = NULL
		 WHERE result IS NOT NULL
		   AND lease_id IN (
			SELECT id FROM leases WHERE released_at IS NOT NULL AND released_at <= ?
		   )`, resultCutoff); err != nil {
		return 0, err
	}
	auditCutoff := now.Add(-AuditRetention).Unix()
	res, err := g.db.Exec(
		`DELETE FROM calls WHERE lease_id IN (
			SELECT id FROM leases WHERE released_at IS NOT NULL AND released_at <= ?
		)`, auditCutoff)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}
