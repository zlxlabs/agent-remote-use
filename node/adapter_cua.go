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

// attachCua 在节点数据目录存在 cua.json 时把 desktop 资源挂到 cua 适配器：
// 同一设备的桌面后端二选一，选择是显式配置（cua.json），不做探测、
// 不按二进制是否存在竞争，也没有 cua 失败退回 agent-desktop 的路径。
// attacher 按名字排序执行，"cua" 先于 "desktop"：cua 先占 desktop，
// attachDesktop 看到已占用即跳过（与 desktop attacher 的先到先得语义一致）。
func attachCua(n *Node) error {
	cfg, err := cua.LoadConfig(n.cfg.DataDir)
	if err != nil {
		return err
	}
	if cfg == nil {
		return nil
	}
	if _, ok := n.inv["desktop"]; ok {
		return nil
	}
	a, err := cua.New(*cfg, n.cfg.DataDir)
	if err != nil {
		return err
	}
	n.inv["desktop"] = a
	if n.cfg.Probe == nil {
		n.cfg.Probe = &Probe{
			SessionState:  currentSessionState,
			Locked:        currentLocked,
			DesktopHealth: a.Health,
		}
	}
	return nil
}
