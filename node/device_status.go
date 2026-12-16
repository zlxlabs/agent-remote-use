package node

import (
	"context"
	"strings"
	"time"

	"github.com/zlxlabs/agent-remote-use/adapter/webbridge"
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
	if reason, failed := n.adapterStartFailure(resource); failed {
		return proto.NewError(proto.TOOL_UNAVAILABLE, reason)
	}
	if n.cfg.Probe != nil && !lease.IsHeadlessCapable(resource) {
		// headless 资源（exec/fs）不依赖屏幕与桌面会话：锁屏、桌面探活失败
		// 与会话不可用都不拦它（#313）；设备级 offline/disabled 由网关侧拒绝。
		r := n.evaluate()
		skipDesktopOnly := r.DesktopOnly && lease.DesktopOnlyAllows(resource)
		if r.DesktopOnly && lease.IsBrowser(resource) {
			return nil
		}
		if !skipDesktopOnly {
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
		if r.DesktopOnly && lease.IsMobile(resource) {
			return n.resourceHealth(resource)
		}
	}
	return n.desktopBackendHealth(resource)
}

func otherDesktopBackend(resource string) bool {
	return lease.IsDesktop(resource) && resource != lease.ResourceDesktop
}

// desktopBackendHealth 只探 desktop:<后端> 自己的 Health；agent-desktop 的
// 探活仍走 Probe.DesktopHealth，避免对 desktop 重复调用。
func (n *Node) desktopBackendHealth(resource string) error {
	if !otherDesktopBackend(resource) {
		return nil
	}
	return n.resourceHealth(resource)
}

func (n *Node) resourceHealth(resource string) error {
	if reason, failed := n.adapterStartFailure(resource); failed {
		return proto.NewError(proto.TOOL_UNAVAILABLE, reason)
	}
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
	n.adapterFailuresMu.RLock()
	hasAdapterFailures := len(n.adapterFailures) > 0
	n.adapterFailuresMu.RUnlock()
	if hasAdapterFailures || n.cfg.Probe != nil {
		return true
	}
	for resource := range n.inv {
		if n.readinessHealth(resource) != nil {
			return true
		}
	}
	return false
}

// collectReadiness 只探已标记未就绪的资源（本代回收判定或 hello_ok 提示）。
// desktop:agent-desktop 由设备级 Probe
// 管辖：只有设备状态为 online（Evaluate 的 DesktopHealth 已通过）时才报
// 一次 ready 解除 tool_unavailable；锁屏、缺权限、设备级 tool_unavailable
// 一律不发条目——桌面永远不经由就绪通道上报 not ready。
// 探活成功就发 ready，recordReadinessFrame 随后停止继续探。
func (n *Node) collectReadiness(seq int64, deviceStatus StatusSnap) []proto.ResourceReadiness {
	names := n.invokerNames()
	out := make([]proto.ResourceReadiness, 0, len(names))
	webbridgeHealth := make(map[*webbridge.Adapter]error)
	for _, resource := range names {
		if reason, failed := n.adapterStartFailure(resource); failed {
			out = append(out, proto.ResourceReadiness{Resource: resource, Ready: false, Reason: reason, Seq: seq})
			continue
		}
		slot, isWebBridge := n.inv[resource].(*webbridge.Slot)
		if !isWebBridge && !n.shouldProbeReadiness(resource) {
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
		if deviceStatus.Status == proto.DeviceLocked || deviceStatus.Status == proto.DevicePermissionMissing {
			// 设备级故障不是资源级未就绪证据；保留探活标记，待设备恢复后再探。
			continue
		}
		item := proto.ResourceReadiness{Resource: resource, Ready: true, Seq: seq}
		var healthErr error
		if isWebBridge {
			group := slot.ReadinessGroup()
			var checked bool
			healthErr, checked = webbridgeHealth[group]
			if !checked {
				healthErr = health()
				webbridgeHealth[group] = healthErr
			}
			if healthErr == nil && !n.shouldProbeReadiness(resource) {
				continue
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
			if isWebBridge && strings.Contains(item.Reason, "WebBridge extension is not connected") {
				item.Reason = "webbridge-extension-disconnected: " + item.Reason
			}
		}
		out = append(out, item)
	}
	return out
}

func (n *Node) statusMessage() proto.WSMessage {
	r := n.evaluate()
	seq := n.nextReadinessSeq()
	return proto.WSMessage{
		Type:              proto.WSDeviceStatus,
		Device:            n.cfg.Device,
		Status:            r.Status,
		Reason:            r.Reason,
		DesktopOnly:       r.DesktopOnly,
		BootID:            n.bootID,
		ResourceReadiness: n.collectReadiness(seq, r),
	}
}

func (n *Node) statusLoop(ctx context.Context, write func(proto.WSMessage) error) {
	ticks := n.cfg.StatusTicks
	if !n.hasReadinessSource() && ticks == nil {
		return
	}
	report := func() bool {
		msg := n.statusMessage()
		if err := write(msg); err != nil {
			proto.Log("-", "-", n.cfg.Device, "device_status write: "+err.Error())
			return false
		}
		n.recordReadinessFrame(msg.ResourceReadiness)
		return true
	}
	if !report() {
		return
	}
	if ticks != nil {
		for {
			select {
			case <-ctx.Done():
				return
			case _, ok := <-ticks:
				if !ok || !report() {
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
			if !report() {
				return
			}
		}
	}
}
