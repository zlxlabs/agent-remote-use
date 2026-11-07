package node

import (
	"github.com/zlxlabs/agent-remote-use/adapter/cua"
)

func init() {
	registerAdapterAttacher("cua", attachCua)
	registerSessionBinder("cua", func(_ string, params []byte, leaseID string) ([]byte, error) {
		return cua.BindSession(params, leaseID)
	})
}

// attachCua 在节点数据目录存在 cua.json 时把 cua 挂到 desktop:cua。
// 不再占用 desktop：agent-desktop 按原逻辑独立挂载。没有 cua.json 时
// 本函数什么都不做。cua 版本检查不写入设备级 DesktopHealth，避免
// DesktopOnly 误伤另一桌面后端；调用路径按资源名探活。
func attachCua(n *Node) error {
	cfg, err := cua.LoadConfig(n.cfg.DataDir)
	if err != nil {
		return err
	}
	if cfg == nil {
		return nil
	}
	a, err := cua.New(*cfg, n.cfg.DataDir)
	if err != nil {
		return err
	}
	resource := a.Decl().Resource
	if _, ok := n.inv[resource]; ok {
		return nil
	}
	n.inv[resource] = a
	if n.cfg.Probe == nil {
		n.cfg.Probe = &Probe{
			SessionState: currentSessionState,
			Locked:       currentLocked,
		}
	}
	return nil
}
