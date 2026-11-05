package node

import (
	"context"
	"net"
	"runtime"
	"strings"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

type Probe struct {
	GOOS          string
	SessionID     func() (uint32, error)
	Locked        func() (bool, error)
	DesktopHealth func() error
	ListenAddrs   func() ([]string, error)
}

type StatusSnap struct {
	Status    string
	Reason    string
	SessionID uint32
}

func (p *Probe) goos() string {
	if p != nil && p.GOOS != "" {
		return p.GOOS
	}
	return runtime.GOOS
}

func (p *Probe) Evaluate() StatusSnap {
	snap := StatusSnap{Status: proto.DeviceOnline}
	if p == nil {
		return snap
	}
	sidFn := p.SessionID
	if sidFn == nil {
		sidFn = currentSessionID
	}
	if sid, err := sidFn(); err != nil {
		snap.Status = proto.DevicePermissionMissing
		snap.Reason = "session id: " + err.Error()
		return snap
	} else {
		snap.SessionID = sid
		if p.goos() == "windows" && sid == 0 {
			snap.Status = proto.DevicePermissionMissing
			snap.Reason = "windows session 0"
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

func (n *Node) checkDeviceReady() error {
	if n.cfg.Probe == nil {
		return nil
	}
	r := n.evaluate()
	switch r.Status {
	case "", proto.DeviceOnline:
		return nil
	case proto.DeviceToolUnavailable:
		return proto.NewError(proto.TOOL_UNAVAILABLE, r.Reason)
	case proto.DevicePermissionMissing:
		if strings.Contains(r.Reason, "session 0") {
			return proto.NewError(proto.DEVICE_UNAVAILABLE, r.Reason)
		}
		return proto.NewError(proto.PERMISSION_MISSING, r.Reason)
	default:
		return proto.NewError(proto.DEVICE_UNAVAILABLE, r.Reason)
	}
}

func (n *Node) statusMessage() proto.WSMessage {
	r := n.evaluate()
	return proto.WSMessage{
		Type:   proto.WSDeviceStatus,
		Device: n.cfg.Device,
		Status: r.Status,
		Reason: r.Reason,
	}
}

func (n *Node) statusLoop(ctx context.Context, write func(proto.WSMessage) error) {
	if n.cfg.Probe == nil && n.cfg.StatusTicks == nil {
		return
	}
	report := func() {
		if err := write(n.statusMessage()); err != nil {
			proto.Log("-", "-", n.cfg.Device, "device_status write: "+err.Error())
		}
	}
	report()
	if n.cfg.StatusTicks != nil {
		for {
			select {
			case <-ctx.Done():
				return
			case _, ok := <-n.cfg.StatusTicks:
				if !ok {
					return
				}
				report()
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
			report()
		}
	}
}
