package node

import (
	"context"
	"time"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// sessionState 是节点对「自己跑在什么会话里」的判定结果；
// 非交互或无法确认都由平台实现在 Interactive=false/error 里表达。
type sessionState struct {
	ID          uint32
	Interactive bool
}

const (
	wtsActiveState       uint32 = 0
	wtsDisconnectedState uint32 = 4
)

// isInteractiveWTSSession 是纯判定：WTS 的 Active 与 Disconnected 都保留
// 用户桌面会话，Session 0 和其他状态不作为交互会话。
func isInteractiveWTSSession(sessionID, connectState uint32) bool {
	return sessionID != 0 && (connectState == wtsActiveState || connectState == wtsDisconnectedState)
}

type Probe struct {
	SessionState  func() (sessionState, error)
	Locked        func() (bool, error)
	DesktopHealth func() error
}

type StatusSnap struct {
	Status    string
	Reason    string
	SessionID uint32
	// SessionUnavailable：会话非交互或无法确认时置位，
	// checkDeviceReady 据此回 DEVICE_UNAVAILABLE 而非 PERMISSION_MISSING。
	SessionUnavailable bool
	// DesktopOnly 表示设备只因桌面工具探活失败而不可用；浏览器仍可使用。
	DesktopOnly bool `json:"desktop_only,omitempty"`
}

func (p *Probe) Evaluate() StatusSnap {
	snap := StatusSnap{Status: proto.DeviceOnline}
	if p == nil {
		return snap
	}
	ssFn := p.SessionState
	if ssFn == nil {
		ssFn = currentSessionState
	}
	// 会话判定：Session 0、SSH、非 Active/Disconnected 状态或无法确认都判不可用。
	if ss, err := ssFn(); err != nil {
		snap.Status = proto.DevicePermissionMissing
		snap.Reason = "session state: " + err.Error()
		snap.SessionUnavailable = true
		return snap
	} else {
		snap.SessionID = ss.ID
		if !ss.Interactive {
			snap.Status = proto.DevicePermissionMissing
			snap.Reason = "session not interactive"
			snap.SessionUnavailable = true
			return snap
		}
	}
	if p.Locked != nil {
		locked, err := p.Locked()
		if err != nil {
			snap.Status = proto.DeviceLocked
			snap.Reason = "lock probe: " + err.Error()
			return snap
		}
		if locked {
			snap.Status = proto.DeviceLocked
			snap.Reason = "screen locked"
			return snap
		}
	}
	if p.DesktopHealth != nil {
		if err := p.DesktopHealth(); err != nil {
			snap.Status = proto.DevicePermissionMissing
			if proto.Is(err, proto.TOOL_UNAVAILABLE) {
				snap.Status = proto.DeviceToolUnavailable
			}
			if pe, ok := err.(*proto.Error); ok && pe.Message != "" {
				snap.Reason = pe.Message
			} else {
				snap.Reason = err.Error()
			}
			snap.DesktopOnly = true
			return snap
		}
	}
	return snap
}

func (n *Node) evaluate() StatusSnap {
	if n.cfg.Probe == nil {
		return StatusSnap{Status: proto.DeviceOnline}
	}
	return n.cfg.Probe.Evaluate()
}

func (n *Node) checkDeviceReady(resource string) error {
	mobileDesktopExemption := false
	if n.cfg.Probe != nil && !lease.IsHeadlessCapable(resource) {
		// headless 资源（exec/fs）不依赖屏幕与桌面会话：锁屏、桌面探活失败
		// 与会话不可用都不拦它（#313）；设备级 offline/disabled 由网关侧拒绝。
		r := n.evaluate()
		if !r.DesktopOnly || !lease.DesktopOnlyAllows(resource) {
			switch r.Status {
			case "", proto.DeviceOnline:
			case proto.DeviceToolUnavailable:
				return proto.NewError(proto.TOOL_UNAVAILABLE, r.Reason)
			case proto.DevicePermissionMissing:
				if r.SessionUnavailable {
					return proto.NewError(proto.DEVICE_UNAVAILABLE, r.Reason)
				}
				return proto.NewError(proto.PERMISSION_MISSING, r.Reason)
			default:
				return proto.NewError(proto.DEVICE_UNAVAILABLE, r.Reason)
			}
		}
		mobileDesktopExemption = r.DesktopOnly && lease.IsMobile(resource)
	}
	if n.shouldCheckResourceHealth(resource, mobileDesktopExemption) {
		return n.resourceHealth(resource)
	}
	return nil
}

func (n *Node) shouldCheckResourceHealth(resource string, mobileDesktopExemption bool) bool {
	// Agent-desktop already uses the device-level probe.
	if resource == lease.ResourceDesktop {
		return false
	}
	inv, _ := n.invoker(resource)
	_, monitored := inv.(interface{ ReadinessGroup() any })
	return monitored || otherDesktopBackend(resource) || mobileDesktopExemption || n.shouldProbeReadiness(resource)
}

func otherDesktopBackend(resource string) bool {
	return lease.IsDesktop(resource) && resource != lease.ResourceDesktop
}

func (n *Node) resourceHealth(resource string) error {
	if health := n.readinessHealth(resource); health != nil {
		return health()
	}
	return nil
}

// 缺少 Health 在普通调用路径上不是故障，但不是解除回收判定的证据。
func (n *Node) readinessHealth(resource string) func() error {
	if resource == lease.ResourceDesktop && n.cfg.Probe != nil && n.cfg.Probe.DesktopHealth != nil {
		return n.cfg.Probe.DesktopHealth
	}
	if inv, ok := n.invoker(resource); ok {
		if h, ok := inv.(interface{ Health() error }); ok {
			return h.Health
		}
	}
	return nil
}

type resourceReadinessState struct {
	seq   int64
	probe bool
}

func (n *Node) shouldProbeReadiness(resource string) bool {
	n.readinessMu.Lock()
	defer n.readinessMu.Unlock()
	return n.readinessStates[resource].probe
}

func (n *Node) rememberReadiness(resource string, seq int64, probe bool) {
	n.readinessMu.Lock()
	defer n.readinessMu.Unlock()
	if n.readinessStates == nil {
		n.readinessStates = make(map[string]resourceReadinessState)
	}
	if current, ok := n.readinessStates[resource]; ok && seq <= current.seq {
		return
	}
	n.readinessStates[resource] = resourceReadinessState{seq: seq, probe: probe}
}

func (n *Node) rememberResourceVerdicts(verdicts []proto.ResourceVerdict) {
	for _, v := range verdicts {
		n.rememberReadiness(v.Resource, v.Seq, v.Clean == proto.CleanProven && !v.Ready)
	}
}

func (n *Node) recordReadinessFrame(items []proto.ResourceReadiness) {
	for _, item := range items {
		n.rememberReadiness(item.Resource, item.Seq, !item.Ready)
	}
}

// trackPendingReadiness 接收 hello_ok 里的未就绪资源。只启用有证明能力的探活。
// 同启动重连也可能收到提示，保留本地序号。
func (n *Node) trackPendingReadiness(items []proto.ResourceReadiness) {
	n.readinessMu.Lock()
	defer n.readinessMu.Unlock()
	for _, it := range items {
		if _, ok := n.inv[it.Resource]; !ok || it.Ready || n.readinessHealth(it.Resource) == nil {
			continue
		}
		state := n.readinessStates[it.Resource]
		state.probe = true
		n.readinessStates[it.Resource] = state
	}
}

func (n *Node) hasReadinessSource() bool {
	if n.cfg.Probe != nil {
		return true
	}
	for resource := range n.inv {
		if n.readinessHealth(resource) != nil {
			return true
		}
	}
	return false
}

// collectReadiness 对持续监测的资源每帧探活，其余只探标记未就绪的资源。
// desktop:agent-desktop 由设备级 Probe
// 管辖：只有设备状态为 online（Evaluate 的 DesktopHealth 已通过）时才报
// 一次 ready 解除 tool_unavailable；锁屏、缺权限、设备级 tool_unavailable
// 一律不发条目——桌面永远不经由就绪通道上报 not ready。
// 非持续监测资源探活成功后，recordReadinessFrame 停止继续探。
func (n *Node) collectReadiness(seq int64, deviceStatus StatusSnap, includeDesktop bool) []proto.ResourceReadiness {
	names := n.invokerNames()
	out := make([]proto.ResourceReadiness, 0, len(names))
	probes := make(map[any]error)
	for _, resource := range names {
		if !includeDesktop && resource == lease.ResourceDesktop {
			continue // 没有新鲜的桌面评估，不能证明桌面就绪。
		}
		inv, _ := n.invoker(resource)
		continuous, monitored := inv.(interface{ ReadinessGroup() any })
		if !monitored && !n.shouldProbeReadiness(resource) {
			continue
		}
		health := n.readinessHealth(resource)
		if health == nil {
			continue
		}
		if resource == lease.ResourceDesktop && n.cfg.Probe != nil && n.cfg.Probe.DesktopHealth != nil {
			if deviceStatus.Status == proto.DeviceOnline {
				out = append(out, proto.ResourceReadiness{Resource: resource, Ready: true, Seq: seq})
			}
			continue
		}
		item := proto.ResourceReadiness{Resource: resource, Ready: true, Seq: seq}
		var healthErr error
		if monitored {
			group := continuous.ReadinessGroup()
			var seen bool
			healthErr, seen = probes[group]
			if !seen {
				healthErr = health()
				probes[group] = healthErr
			}
		} else {
			healthErr = health()
		}
		if healthErr != nil {
			item.Ready = false
			if pe, ok := healthErr.(*proto.Error); ok && pe.Message != "" {
				item.Reason = pe.Message
			} else {
				item.Reason = healthErr.Error()
			}
		}
		out = append(out, item)
	}
	return out
}

func (n *Node) statusMessage() proto.WSMessage {
	seq := n.nextReadinessSeq()
	return n.statusMessageFor(seq, n.evaluate(), true)
}

func (n *Node) statusMessageFor(seq int64, r StatusSnap, includeDesktop bool) proto.WSMessage {
	return proto.WSMessage{
		Type:              proto.WSDeviceStatus,
		Device:            n.cfg.Device,
		Status:            r.Status,
		Reason:            r.Reason,
		DesktopOnly:       r.DesktopOnly,
		BootID:            n.bootID,
		ResourceReadiness: n.collectReadiness(seq, r, includeDesktop),
	}
}

func (n *Node) notifyReadinessChange() {
	select {
	case n.readinessNotify <- struct{}{}:
	default:
	}
}

func (n *Node) statusLoop(ctx context.Context, write func(proto.WSMessage) error) {
	ticks := n.cfg.StatusTicks
	if !n.hasReadinessSource() && ticks == nil {
		return
	}
	var lastSnap StatusSnap
	report := func(full bool) bool {
		// 先分配序号再评估，保证评估期间发生的 reclaim 判定拿到更大 seq。
		seq := n.nextReadinessSeq()
		select {
		case <-n.readinessNotify:
		default:
		}
		if full {
			lastSnap = n.evaluate()
		}
		msg := n.statusMessageFor(seq, lastSnap, full)
		if err := write(msg); err != nil {
			proto.Log("-", "-", n.cfg.Device, "device_status write: "+err.Error())
			return false
		}
		n.recordReadinessFrame(msg.ResourceReadiness)
		return true
	}
	if !report(true) {
		return
	}
	if ticks != nil {
		for {
			select {
			case <-ctx.Done():
				return
			case _, ok := <-ticks:
				if !ok || !report(true) {
					return
				}
			}
		}
	}
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if !report(true) {
				return
			}
		case <-n.readinessNotify:
			if !report(false) {
				return
			}
		}
	}
}
