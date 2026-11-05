package node

import (
	"github.com/zlxlabs/agent-remote-use/adapter/desktop"
	"github.com/zlxlabs/agent-remote-use/adapter/webbridge"
)

func init() {
	registerAdapter("desktop", func(dir string) Invoker {
		return desktop.New(desktop.Config{DataDir: dir})
	})
}

func attachDesktop(n *Node) {
	attachWebBridge(n)
	if _, ok := n.inv["desktop"]; ok {
		return
	}
	if n.cfg.DesktopBin == "" {
		probe := desktop.New(desktop.Config{DataDir: n.cfg.DataDir})
		if _, err := probe.ResolveBin(); err != nil {
			return
		}
	}
	a := desktop.New(desktop.Config{Bin: n.cfg.DesktopBin, DataDir: n.cfg.DataDir})
	n.inv["desktop"] = a
	if n.cfg.Probe == nil {
		n.cfg.Probe = defaultProbe(a)
	}
}

func bindDesktopSession(resource string, params []byte, leaseID string) ([]byte, error) {
	if profile, ok := webbridge.ProfileFromResource(resource); ok {
		return webbridge.BindSession(params, leaseID, profile)
	}
	if resource != "desktop" {
		return params, nil
	}
	return desktop.BindSession(params, leaseID)
}

func defaultProbe(a *desktop.Adapter) *Probe {
	// 会话判定源同时喂 Probe 和适配器 Health（空列表判据）。
	a.SessionInteractive = func() (bool, error) {
		ss, err := currentSessionState()
		return ss.Interactive, err
	}
	return &Probe{
		SessionState:  currentSessionState,
		Locked:        stubLocked,
		DesktopHealth: a.Health,
	}
}
