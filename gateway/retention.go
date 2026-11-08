package gateway

import (
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// retentionSweep 删除过期文件（磁盘字节与行）和超保留期的调用记录。
// 由现有 sweeper 每拍调用；单文件删除失败（如 Windows 占用）记日志并留给下一周期，不另做重试。
func (g *Gateway) retentionSweep(now time.Time) {
	if _, err := g.cleanupExpiredFiles(now); err != nil {
		proto.Log("-", "-", "-", "retention_sweep files: "+err.Error())
	}
	if _, err := g.cleanupExpiredCalls(now); err != nil {
		proto.Log("-", "-", "-", "retention_sweep calls: "+err.Error())
	}
}

// cleanupExpiredCalls 删除租约实际结束后已超过 7 天的调用行。
// 去重记录与结果同长（设计 docs/designs/agent-remote-use.md:158,161）；
// 未归还的租约不删调用。审计 90 天无独立表，不在此另删。
func (g *Gateway) cleanupExpiredCalls(now time.Time) (int, error) {
	cutoff := now.Add(-proto.ArtifactRetention).Unix()
	res, err := g.db.Exec(
		`DELETE FROM calls WHERE lease_id IN (
			SELECT id FROM leases WHERE released_at IS NOT NULL AND released_at <= ?
		)`, cutoff)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}
