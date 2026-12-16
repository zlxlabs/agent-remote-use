package gateway

import (
	"fmt"
	"time"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// 心跳周期由测试覆盖；生产为 5 秒（设计：网关停机不计入 TTL）。
var heartbeatInterval = 5 * time.Second

// startHeartbeat 周期写存活时间戳；写失败只记日志（观测初始化之外允许 fail-open，
// 但每次降级都留可 grep 的日志）。返回停止函数。
func (g *Gateway) startHeartbeat() {
	if g.heartStop != nil {
		return
	}
	stop := make(chan struct{})
	g.heartStop = stop
	interval := heartbeatInterval
	if err := g.writeAlive(g.clock.Now().UTC()); err != nil {
		proto.Log("-", "-", "-", "heartbeat write failed: "+err.Error())
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				if err := g.writeAlive(g.clock.Now().UTC()); err != nil {
					proto.Log("-", "-", "-", "heartbeat write failed: "+err.Error())
				}
			}
		}
	}()
}

func (g *Gateway) stopHeartbeat() {
	if g.heartStop == nil {
		return
	}
	close(g.heartStop)
	g.heartStop = nil
}

// recoverLeases 在启动时执行停机顺延：以「到期时间 - 最后存活时间」为原剩余时长，
// 把未过期租约的到期时间设为当前时间加剩余时长（不少于 60 秒，硬上限 4 小时）；
// 停机期间已到期的标记待回收。必须在开始服务前调用一次。
func (g *Gateway) recoverLeases() {
	now := g.clock.Now().UTC()
	lastAlive, ok := g.lastAlive()
	if !ok {
		// 没有上一次存活的记录：按无顺延处理（剩余即到期时间与当前之差）。
		lastAlive = now
	} else if err := g.writeAlive(now); err != nil {
		proto.Log("-", "-", "-", "recover heartbeat write failed: "+err.Error())
	}
	// 启动时没有任何节点连着；清理停机前遗留的连接状态，节点重连后重新上报。
	if _, err := g.db.Exec(`UPDATE devices SET reported_status = ?, status = CASE WHEN disabled = 1 THEN ? ELSE ? END WHERE COALESCE(reported_status, status) IN (?, ?, ?, ?)`,
		proto.DeviceOffline, proto.DeviceDisabled, proto.DeviceOffline, proto.DeviceOnline, proto.DeviceLocked, proto.DevicePermissionMissing, proto.DeviceToolUnavailable); err != nil {
		proto.Log("-", "-", "-", "recover mark offline: "+err.Error())
	}
	leases, err := g.loadRecoverableLeases()
	if err != nil {
		proto.Log("-", "-", "-", "recover load leases: "+err.Error())
		return
	}
	for _, l := range leases {
		out, changed := lease.Recover(now, lastAlive, l)
		if !changed {
			if m, marked := lease.MarkExpired(now, l); marked {
				if err := g.updateReclaim(m); err != nil {
					proto.Log("-", m.ID, m.Device, "recover mark expired: "+err.Error())
				} else {
					proto.Log("-", m.ID, m.Device, "lease expired during downtime, pending reclaim")
				}
			}
			continue
		}
		if err := g.updateLeaseTimes(out); err != nil {
			proto.Log("-", out.ID, out.Device, "recover extend: "+err.Error())
			continue
		}
		proto.Log("-", out.ID, out.Device, fmt.Sprintf("lease extended after gateway restart, expires_at=%d", out.ExpiresAt.Unix()))
	}
}

// sweepExpiredNow 周期扫描并标记过期租约；被标记的租约推送 release 给节点
// （丢弃本地租约、拒绝后续调用），并下发回收指令（置 draining，节点执行
// 回收序列，结果经 reclaim_result 应用）。
func (g *Gateway) sweepExpiredNow() {
	now := g.clock.Now().UTC()
	g.mu.Lock()
	marked, err := g.sweepExpired(now)
	if err != nil {
		g.mu.Unlock()
		proto.Log("-", "-", "-", "sweep expired: "+err.Error())
		g.retentionSweep(now)
		return
	}
	type leasePush struct {
		sess *wsSession
		l    *lease.Lease
	}
	var pushes []leasePush
	for _, l := range marked {
		pushes = append(pushes, leasePush{sess: g.conns[l.Device], l: l})
	}
	g.mu.Unlock()
	for _, p := range pushes {
		if p.sess != nil {
			g.pushLeaseTo(p.sess, p.l, "release")
		}
		// 过期回收：节点完成序列后经 reclaim_result 恢复或隔离。
		if err := g.startReclaim(p.l.Device, p.l.ID); err != nil {
			proto.Log("-", p.l.ID, p.l.Device, "expired reclaim dispatch: "+err.Error())
		}
	}
	if len(marked) > 0 {
		for _, l := range marked {
			proto.Log("-", l.ID, l.Device, "lease expired, pending reclaim")
		}
	}
	// 每拍从数据库对账推进已提交的待回收意图（#449 A8）：release/清扫
	// 只写 reclaim_pending_at 而派发失败（写帧失败、循环中断）的租约，
	// 不能等下一次 hello 才补发。startReclaim 幂等（在飞键）且对已终态
	// （隔离）资源不重复派发；设备离线的租约 sess==nil 自然跳过。
	g.reconcilePendingReclaims()
	g.retentionSweep(now)
}

// startSweeper 周期标记过期租约；与心跳同一个周期即可（5 秒粒度足够）。
func (g *Gateway) startSweeper() {
	if g.sweepStop != nil {
		return
	}
	stop := make(chan struct{})
	g.sweepStop = stop
	interval := heartbeatInterval
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				g.sweepExpiredNow()
			}
		}
	}()
}

func (g *Gateway) stopSweeper() {
	if g.sweepStop == nil {
		return
	}
	close(g.sweepStop)
	g.sweepStop = nil
}
