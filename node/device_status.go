package node

import (
	"context"
	"net"
	"time"

	cuadecl "github.com/zlxlabs/agent-remote-use/adapter/cua/decl"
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
	ListenAddrs   func() ([]string, error)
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
	if p.ListenAddrs != nil {
		addrs, err := p.ListenAddrs()
		if err != nil {
			snap.Status = proto.DevicePermissionMissing
			snap.Reason = "listen addrs: " + err.Error()
			return snap
		}
		if !loopbackOnly(addrs) {
			snap.Status = proto.DevicePermissionMissing
			snap.Reason = "upstream bound off loopback"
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

func loopbackOnly(addrs []string) bool {
	for _, a := range addrs {
		host := a
		if h, _, err := net.SplitHostPort(a); err == nil {
			host = h
		}
		ip := net.ParseIP(host)
		if ip == nil || !ip.IsLoopback() {
			return false
		}
	}
	return true
}

func (n *Node) evaluate() StatusSnap {
	if n.cfg.Probe == nil {
		return StatusSnap{Status: proto.DeviceOnline}
	}
	return n.cfg.Probe.Evaluate()
}

func (n *Node) checkDeviceReady(resource string) error {
	if n.cfg.Probe != nil {
		r := n.evaluate()
		skipDesktopOnly := r.DesktopOnly && (lease.IsBrowser(resource) || otherDesktopBackend(resource))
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
	if resource == lease.ResourceDesktop && n.cfg.Probe != nil && n.cfg.Probe.DesktopHealth != nil {
		return n.cfg.Probe.DesktopHealth()
	}
	if inv, ok := n.invoker(resource); ok {
		if h, ok := inv.(interface{ Health() error }); ok {
			return h.Health()
		}
	}
	return nil
}

// periodicReadyResource 报告该资源是否可在常规设备状态周期里调用 Health()。
// 桌面由设备级 Probe 管辖；WebBridge Health 会 Start 进程；cua/ego 每次
// 拉起 --version。它们只在启动首帧或此前报告未就绪后探活。
func periodicReadyResource(resource string) bool {
	if resource == lease.ResourceDesktop || lease.IsBrowser(resource) || resource == cuadecl.Declaration.Resource {
		return false
	}
	return true
}

type resourceReadinessState struct {
	seq   int64
	probe bool
}

func (n *Node) initialReadinessPendingState() bool {
	n.readinessMu.Lock()
	defer n.readinessMu.Unlock()
	return n.initialReadinessPending
}

func (n *Node) finishInitialReadiness() {
	n.readinessMu.Lock()
	n.initialReadinessPending = false
	n.readinessMu.Unlock()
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

func (n *Node) hasReadinessSource() bool {
	if n.cfg.Probe != nil {
		return true
	}
	for _, inv := range n.inv {
		if _, ok := inv.(interface{ Health() error }); ok {
			return true
		}
	}
	return false
}

func (n *Node) collectReadiness(seq int64, probeAll bool, deviceStatus StatusSnap) []proto.ResourceReadiness {
	names := n.invokerNames()
	out := make([]proto.ResourceReadiness, 0, len(names))
	for _, resource := range names {
		if !probeAll && !periodicReadyResource(resource) && !n.shouldProbeReadiness(resource) {
			continue
		}
		if deviceStatus.Status == proto.DeviceLocked || deviceStatus.Status == proto.DevicePermissionMissing {
			n.rememberReadiness(resource, seq, true)
			continue
		}
		item := proto.ResourceReadiness{Resource: resource, Ready: true, Seq: seq}
		var healthErr error
		include := true
		if resource == lease.ResourceDesktop && n.cfg.Probe != nil && n.cfg.Probe.DesktopHealth != nil {
			switch deviceStatus.Status {
			case "", proto.DeviceOnline:
				// Evaluate 已调用 DesktopHealth；复用结果，避免再启动一次探活。
			case proto.DeviceToolUnavailable:
				healthErr = proto.NewError(proto.TOOL_UNAVAILABLE, deviceStatus.Reason)
			default:
				// 锁屏或设备级权限故障不是资源级工具未就绪证据。
				include = false
			}
		} else {
			healthErr = n.resourceHealth(resource)
		}
		if !include {
			continue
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
	r := n.evaluate()
	seq := n.nextReadinessSeq()
	probeAll := n.initialReadinessPendingState()
	return proto.WSMessage{
		Type:              proto.WSDeviceStatus,
		Device:            n.cfg.Device,
		Status:            r.Status,
		Reason:            r.Reason,
		DesktopOnly:       r.DesktopOnly,
		BootID:            n.bootID,
		ResourceReadiness: n.collectReadiness(seq, probeAll, r),
	}
}

func (n *Node) statusLoop(ctx context.Context, write func(proto.WSMessage) error) {
	ticks := n.cfg.StatusTicks
	if !n.hasReadinessSource() && ticks == nil {
		return
	}
	report := func() bool {
		initial := n.initialReadinessPendingState()
		msg := n.statusMessage()
		if err := write(msg); err != nil {
			proto.Log("-", "-", n.cfg.Device, "device_status write: "+err.Error())
			return false
		}
		n.recordReadinessFrame(msg.ResourceReadiness)
		if initial {
			n.finishInitialReadiness()
		}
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
