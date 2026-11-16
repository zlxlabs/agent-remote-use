package node

import (
	"github.com/zlxlabs/agent-remote-use/adapter/agentdevice"
)

func init() {
	registerAdapterAttacher("agentdevice", attachAgentDevice)
	registerSessionBinder("agentdevice", func(_ string, params []byte, leaseID string) ([]byte, error) {
		return agentdevice.BindSession(params, leaseID)
	})
}

// attachAgentDevice 在节点数据目录存在 agentdevice.json 时把 agentdevice
// 挂到同名资源；没有配置文件时本函数什么都不做（行为与没有本适配器一致），
// 配置解析失败或二进制缺失 fail fast（照 cua）。Start 的版本闸由适配器的
// 生命周期方法承担：版本不符时 startAdapters 失败、节点不上线，资源不可用，
// 不静默挂载为可用。
func attachAgentDevice(n *Node) error {
	cfg, err := agentdevice.LoadConfig(n.cfg.DataDir)
	if err != nil {
		return err
	}
	if cfg == nil {
		return nil
	}
	a, err := agentdevice.New(*cfg, n.cfg.DataDir)
	if err != nil {
		return err
	}
	resource := a.Decl().Resource
	if _, ok := n.inv[resource]; ok {
		return nil
	}
	n.inv[resource] = a
	return nil
}
