package node

import (
	"github.com/zlxlabs/agent-remote-use/adapter/desktop"
	"github.com/zlxlabs/agent-remote-use/lease"
)

func init() {
	registerAdapter("desktop", func(dir string) Invoker {
		return desktop.New(desktop.Config{DataDir: dir})
	})
	registerAdapterAttacher("desktop", attachDesktop)
	registerSessionBinder("desktop", func(_ string, params []byte, leaseID string) ([]byte, error) {
		return desktop.BindSession(params, leaseID)
	})
}

func attachDesktop(n *Node) error {
	if _, ok := n.inv[lease.ResourceDesktop]; ok {
		return nil
	}
	if n.cfg.DesktopBin == "" {
		probe := desktop.New(desktop.Config{DataDir: n.cfg.DataDir})
		if _, err := probe.ResolveBin(); err != nil {
			return nil
		}
	}
	a := desktop.New(desktop.Config{Bin: n.cfg.DesktopBin, DataDir: n.cfg.DataDir})
	n.inv[lease.ResourceDesktop] = a
	p := defaultProbe(a)
	if n.cfg.Probe == nil {
		n.cfg.Probe = p
	} else if n.cfg.Probe.DesktopHealth == nil {
		// cua 可能已写入会话/锁屏探测；补上 agent-desktop 的 DesktopHealth。
		n.cfg.Probe.DesktopHealth = p.DesktopHealth
	}
	return nil
}

func defaultProbe(a *desktop.Adapter) *Probe {
	// 会话判定源同时喂 Probe 和适配器 Health（空列表判据）。
	a.SessionInteractive = func() (bool, error) {
		ss, err := currentSessionState()
		return ss.Interactive, err
	}
	return &Probe{
		SessionState:  currentSessionState,
		Locked:        currentLocked,
		DesktopHealth: a.Health,
	}
}
