package node

import (
	"github.com/zlxlabs/agent-remote-use/adapter/exec"
	"github.com/zlxlabs/agent-remote-use/proto"
)

const execResource = "exec"

func init() {
	registerAdapter(execResource, func(dir string) Invoker { return exec.New(dir) })
	// 接入 #11 的适配器生命周期：New 经 attachRegisteredAdapters 统一挂载。
	registerAdapterAttacher(execResource, attachExec)
}

// attachExec 在设备配置允许 exec 时注册适配器（设计能力分级：节点校验设备
// 配置，node run --allow-exec）。未允许时不注册，authorize 阶段直接
// CAPABILITY_DENIED，不产生调用行。
func attachExec(n *Node) error {
	if !n.cfg.AllowExec {
		return nil
	}
	if _, ok := n.inv[execResource]; ok {
		return nil
	}
	n.inv[execResource] = adapterFactories[execResource](n.cfg.DataDir)
	return nil
}

// callCanceler 由支持调用级终止的适配器实现（exec：终止进程树；第二个
// 消费者是回收中止分支之外的显式 call cancel 推送）。
type callCanceler interface{ CancelCall(dispatchID string) bool }

// handleCallCancel 处理网关的 call_cancel 推送：找到在途调用并请求适配器
// 终止。找不到（已结束/未注册）时幂等忽略——网关侧已把调用标为 FAILED。
func (n *Node) handleCallCancel(msg proto.WSMessage) {
	n.opsMu.Lock()
	ic, ok := n.inflight[msg.DispatchID]
	n.opsMu.Unlock()
	if !ok {
		proto.Log(msg.CallID, msg.LeaseID, n.cfg.Device, "call_cancel: dispatch not inflight")
		return
	}
	inv, ok := n.invoker(ic.resource)
	if !ok {
		return
	}
	c, ok := inv.(callCanceler)
	if !ok {
		return
	}
	if c.CancelCall(msg.DispatchID) {
		proto.Log(msg.CallID, msg.LeaseID, n.cfg.Device, "call_cancel delivered")
	}
}
