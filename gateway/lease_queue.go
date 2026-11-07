package gateway

import (
	"time"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// 排队只存在于 CLI --wait 的长连接上，上限 30 分钟；
// 连接断开立即出队；FIFO；桌面前队不许可浏览器插队。
const maxWaitSeconds = 30 * 60

type queueResult struct {
	l   *lease.Lease
	err error
}

type queueEntry struct {
	device   string
	tokenID  string
	wants    []string
	ttl      time.Duration
	deadline time.Time
	ch       chan queueResult
}

func (g *Gateway) enqueueLocked(e *queueEntry) {
	g.queue = append(g.queue, e)
}

func (g *Gateway) dequeueLocked(e *queueEntry) bool {
	for i, q := range g.queue {
		if q == e {
			g.queue = append(g.queue[:i], g.queue[i+1:]...)
			return true
		}
	}
	return false
}

// queuedWantsLocked 返回设备上队列中的资源诉求，供防饿死检查。
func (g *Gateway) queuedWantsLocked(device string) [][]string {
	var out [][]string
	for _, q := range g.queue {
		if q.device == device {
			out = append(out, q.wants)
		}
	}
	return out
}

// tryGrantLocked 校验并授予队首条目；返回 nil 表示此刻不能授予。
// 返回的 err 区分：BUSY（设备离线/资源被占，继续等）与
// DEVICE_UNAVAILABLE 及内部错误（出队并立即失败，fail fast）。
func (g *Gateway) tryGrantLocked(now time.Time, e *queueEntry) (*lease.Lease, error) {
	dev, err := g.getDevice(e.device)
	if err != nil {
		return nil, proto.NewError(proto.BUSY, "queue wait: "+err.Error())
	}
	for _, resource := range e.wants {
		err := g.grantAllowsResource(dev, resource)
		if err == nil {
			continue
		}
		// 已声明且非 DesktopOnly：拒绝来自设备状态（offline/locked 等），
		// 状态可能恢复，保持 BUSY 继续等；未声明（声明只在 hello 发布，
		// 等不来）或 DesktopOnly 属不可恢复，fail fast 出队。
		if g.resourceDeclaredLocked(dev.Name, resource) && !g.desktopOnly[dev.Name] {
			return nil, proto.NewError(proto.BUSY, "device offline")
		}
		return nil, err
	}
	holdings, err := g.loadHoldings()
	if err != nil {
		return nil, err
	}
	states, err := g.loadResourceStates()
	if err != nil {
		return nil, err
	}
	if err := lease.CheckAcquire(e.device, e.wants, holdings, states); err != nil {
		return nil, err
	}
	lid, err := proto.NewID("l_")
	if err != nil {
		return nil, err
	}
	l := lease.Acquire(now, lid, e.device, e.tokenID, e.wants, e.ttl)
	if err := g.insertLease(l); err != nil {
		return nil, err
	}
	return l, nil
}

// pumpLocked 从队首开始授予可授予的条目，授予后从头重扫；
// 严格 FIFO：队首不能授予就不看后面的条目（配合防饿死规则，
// 桌面请求在队时浏览器条目不会被越过）。返回本轮授予的租约，
// 调用方在解锁后推送给节点。
func (g *Gateway) pumpLocked(now time.Time, device string) ([]*lease.Lease, error) {
	var granted []*lease.Lease
	for {
		var head *queueEntry
		for _, q := range g.queue {
			if q.device == device {
				head = q
				break
			}
		}
		if head == nil {
			return granted, nil
		}
		l, err := g.tryGrantLocked(now, head)
		if err == nil {
			g.dequeueLocked(head)
			head.ch <- queueResult{l: l}
			granted = append(granted, l)
			continue
		}
		if proto.Is(err, proto.BUSY) {
			// 队首被占或设备离线：严格 FIFO，不越过队首，继续等。
			return granted, nil
		}
		// DEVICE_UNAVAILABLE（资源进入不可恢复状态）或内部错误：
		// 立即出队并把错误送达等待者。
		g.dequeueLocked(head)
		head.ch <- queueResult{err: err}
		continue
	}
}
