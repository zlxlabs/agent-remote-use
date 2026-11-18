package node

import (
	"github.com/zlxlabs/agent-remote-use/adapter/agentdevice"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func init() {
	registerAdapterAttacher("agentdevice", attachAgentDevice)
	registerSessionBinder("agentdevice", func(_ string, params []byte, leaseID string) ([]byte, error) {
		return agentdevice.BindSession(params, leaseID)
	})
}

// attachAgentDevice 在节点数据目录存在 agentdevice.json 时按 targets 把每个
// resource 挂到 n.inv[resource]；没有配置文件时本函数什么都不做（行为与没有
// 本适配器一致），配置解析失败或二进制缺失 fail fast（照 cua）。Start 的版本
// 闸由适配器的生命周期方法承担：多 target 共享同一份闸；版本不符时只把
// 该生命周期绑定的资源标记为 tool_unavailable，其他资源仍可使用。
func attachAgentDevice(n *Node) error {
	cfg, err := agentdevice.LoadConfig(n.cfg.DataDir)
	if err != nil {
		return err
	}
	if cfg == nil {
		return nil
	}
	host, err := agentdevice.New(*cfg, n.cfg.DataDir)
	if err != nil {
		return err
	}
	for _, target := range cfg.Targets {
		if _, ok := n.inv[target.Resource]; ok {
			return proto.NewError(proto.BAD_REQUEST, "duplicate resource "+target.Resource)
		}
		n.inv[target.Resource] = host.Bind(target.Resource)
	}
	return nil
}
