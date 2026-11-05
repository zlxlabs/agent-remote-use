package node

import "github.com/zlxlabs/agent-remote-use/adapter/desktop"

func init() {
	registerAdapter("desktop", func(dir string) Invoker {
		return desktop.New(desktop.Config{DataDir: dir})
	})
}

func attachDesktop(n *Node) {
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
	if resource != "desktop" {
		return params, nil
	}
	return desktop.BindSession(params, leaseID)
}

func defaultProbe(a *desktop.Adapter) *Probe {
	return &Probe{
		SessionID:     currentSessionID,
		Locked:        stubLocked,
		DesktopHealth: a.Health,
	}
}
