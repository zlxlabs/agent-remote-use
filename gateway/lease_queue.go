package gateway

import (
	"time"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// 排队只存在于 CLI --wait 的长连接上，上限 30 分钟；
// 连接断开立即出队；一个请求一个条目，候选集合内先来先服务。
const maxWaitSeconds = 30 * 60

type queueResult struct {
	l   *lease.Lease
	err error
}

type queueEntry struct {
	// leaseID 是客户端前置生成的租约号（#494）：入队时即冻结，出队授予
	// 直接用它落库；同号在队内唯一（acquire 入口拒绝重复）。
	leaseID string
	// devices 是入队时冻结的候选集合。device 留给只填单台的既有构造；
	// 到达序就是 g.queue 下标，不另编号、不按设备复制。
	devices  []string
	device   string
	tokenID  string
	wants    []string
	ttl      time.Duration
	deadline time.Time
	ch       chan queueResult
	// 持有凭证（#215/#494）：排队授予的租约同样落客户端哈希；secret
	// 明文只在客户端，网关只见 holder_key_hash，不落日志。
	holderLabel   string
	holderKeyHash string
}

func (e *queueEntry) candidates() []string {
	if len(e.devices) > 0 {
		return e.devices
	}
	if e.device != "" {
		return []string{e.device}
	}
	return nil
}

func (e *queueEntry) hasDevice(name string) bool {
	for _, d := range e.candidates() {
		if d == name {
			return true
		}
	}
	return false
}

func wantsConflict(a, b []string) bool {
	for _, x := range a {
		for _, y := range b {
			if lease.Conflicts(x, y) {
				return true
			}
		}
	}
	return false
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

// queuedWantsLocked 返回候选集合含该设备的排队诉求，供 FairnessBlocked。
func (g *Gateway) queuedWantsLocked(device string) [][]string {
	var out [][]string
	for _, q := range g.queue {
		if q.hasDevice(device) {
			out = append(out, q.wants)
		}
	}
	return out
}

// queueBlocksDeviceLocked：更早未满足请求在交集设备上冲突则挡住 e（含桌面互斥）。
func (g *Gateway) queueBlocksDeviceLocked(e *queueEntry, device string) bool {
	for _, q := range g.queue {
		if q == e {
			return false
		}
		if q.hasDevice(device) && wantsConflict(q.wants, e.wants) {
			return true
		}
	}
	return false
}

// tryGrantLocked 在候选集合里找一台可授的设备；同一条目只授予一次。
// BUSY = 还有候选可恢复（占着/离线/禁用/被更早请求挡住），继续等。
// 其它错误 = 全部候选永久不可用或内部错误，出队 fail fast。
func (g *Gateway) tryGrantLocked(now time.Time, e *queueEntry) (*lease.Lease, error) {
	holdings, err := g.loadHoldings()
	if err != nil {
		return nil, err
	}
	states, err := g.loadResourceStates()
	if err != nil {
		return nil, err
	}
	var busy, unavailable error
	anyTemp := false
	for _, name := range e.candidates() {
		dev, err := g.getDevice(name)
		if err != nil {
			if proto.Is(err, proto.NO_MATCH) {
				if unavailable == nil {
					unavailable = err
				}
				continue
			}
			return nil, err
		}
		if dev.Status == proto.DeviceDisabled {
			anyTemp = true
			if busy == nil {
				busy = proto.NewError(proto.BUSY, "queued-device-disabled: device "+name+" is disabled")
			}
			continue
		}
		if g.queueBlocksDeviceLocked(e, name) {
			anyTemp = true
			if busy == nil {
				busy = proto.NewError(proto.BUSY, "queued request ahead")
			}
			continue
		}
		var grantErr error
		temp := false
		for _, resource := range e.wants {
			if err := g.grantAllowsResource(dev, resource); err != nil {
				if g.resourceDeclaredLocked(dev.Name, resource) && !g.desktopOnly[dev.Name] {
					temp = true
					grantErr = proto.NewError(proto.BUSY, "device offline")
				} else {
					grantErr = err
				}
				break
			}
		}
		if grantErr != nil {
			if temp {
				anyTemp = true
				if busy == nil {
					busy = grantErr
				}
			} else if unavailable == nil {
				unavailable = grantErr
			}
			continue
		}
		if err := lease.CheckAcquire(name, e.wants, holdings, states); err != nil {
			if proto.Is(err, proto.BUSY) {
				anyTemp = true
				if busy == nil {
					busy = err
				}
			} else if unavailable == nil {
				unavailable = err
			}
			continue
		}
		l := lease.Acquire(now, e.leaseID, name, e.tokenID, e.wants, e.ttl)
		l.HolderKeyHash = e.holderKeyHash
		l.HolderLabel = e.holderLabel
		if err := g.insertLease(l); err != nil {
			return nil, err
		}
		return l, nil
	}
	if anyTemp {
		return nil, busy
	}
	if unavailable != nil {
		return nil, unavailable
	}
	return nil, proto.NewError(proto.BUSY, "queue wait")
}

// pumpLocked 按全局到达序扫描；队首 BUSY 时仍看后面不相交/不冲突的条目。
// device 是触发源（回收完成的那台），签名保持给 reclaim_engine 调用方。
func (g *Gateway) pumpLocked(now time.Time, device string) ([]*lease.Lease, error) {
	var granted []*lease.Lease
	for {
		progressed := false
		for _, head := range g.queue {
			l, err := g.tryGrantLocked(now, head)
			if err == nil {
				g.dequeueLocked(head)
				head.ch <- queueResult{l: l}
				granted = append(granted, l)
				progressed = true
				break
			}
			if proto.Is(err, proto.BUSY) {
				continue
			}
			g.dequeueLocked(head)
			head.ch <- queueResult{err: err}
			progressed = true
			break
		}
		if !progressed {
			return granted, nil
		}
	}
}
