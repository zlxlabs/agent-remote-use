package node

import (
	"context"
	"net"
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

// periodicReadyResource 报告该资源能否在设备状态周期里调用 Health()。
// 桌面由设备级 Probe 管辖；WebBridge Health 会 Start 进程；cua/ego 每次
// 拉起 --version，周期里都不探，只在回收 healthCheck 时探。
func periodicReadyResource(resource string) bool {
	if resource == lease.ResourceDesktop || lease.IsBrowser(resource) || resource == "desktop:cua" {
		return false
	}
	return true
}

func (n *Node) collectReadiness(seq int64) []proto.ResourceReadiness {
	names := n.invokerNames()
	out := make([]proto.ResourceReadiness, 0, len(names))
	for _, resource := range names {
		if !periodicReadyResource(resource) {
			continue
		}
		item := proto.ResourceReadiness{Resource: resource, Ready: true, Seq: seq}
		if err := n.resourceHealth(resource); err != nil {
			item.Ready = false
			if pe, ok := err.(*proto.Error); ok && pe.Message != "" {
				item.Reason = pe.Message
			} else {
				item.Reason = err.Error()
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
		ResourceReadiness: n.collectReadiness(seq),
	}
}

func (n *Node) statusLoop(ctx context.Context, write func(proto.WSMessage) error) {
	ticks := n.cfg.StatusTicks
	if n.cfg.Probe == nil && ticks == nil {
		return
	}
	report := func() bool {
		if err := write(n.statusMessage()); err != nil {
			proto.Log("-", "-", n.cfg.Device, "device_status write: "+err.Error())
			return false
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
