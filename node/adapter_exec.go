package node

import (
	"encoding/json"
	"strings"

	"github.com/zlxlabs/agent-remote-use/adapter/exec"
	execdecl "github.com/zlxlabs/agent-remote-use/adapter/exec/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

const execResource = "exec"

func init() {
	registerAdapter(execResource, func(dir string) Invoker { return exec.New(dir) })
	registerAdapterAttacher(execResource, attachExec)
	registerCallAdapter(execResource, execCallAdapter{})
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

// execCallAdapter keeps exec's argv-specific security checks and file conversion
// at the adapter boundary while the shared stages retain caller parameters.
type execCallAdapter struct{}

func (execCallAdapter) AuthorizeCall(env *callEnv, _ CallContext, _ string, params []byte) error {
	if !env.n.cfg.AllowExec {
		return proto.NewError(proto.CAPABILITY_DENIED, "exec capability is not allowed on this device")
	}
	// #313：exec 是 headless 资源，不再要求租约同时持有桌面资源；
	// 可单独持有，也可与浏览器、fs 同租并行。
	var p execdecl.Params
	if len(params) > 0 && string(params) != "null" {
		if err := json.Unmarshal(params, &p); err != nil {
			return proto.NewError(proto.BAD_REQUEST, "exec params must be a JSON object")
		}
	}
	if len(p.Argv) == 0 || p.Argv[0] == "" {
		return proto.NewError(proto.BAD_REQUEST, "exec requires a non-empty argv")
	}
	for _, arg := range p.Argv {
		if name, ok := strings.CutPrefix(arg, execdecl.SecretRefPrefix); ok {
			if _, ok := p.Secrets[name]; !ok {
				return proto.NewError(proto.BAD_REQUEST, "missing --secret-arg value for "+name)
			}
		}
	}
	for k, v := range p.Env {
		if k == "" || strings.ContainsAny(k, "=\x00") {
			return proto.NewError(proto.BAD_REQUEST, "exec env key must be non-empty without = or NUL")
		}
		if name, ok := strings.CutPrefix(v, execdecl.SecretRefPrefix); ok {
			if _, ok := p.Secrets[name]; !ok {
				return proto.NewError(proto.BAD_REQUEST, "missing secret value for env "+k)
			}
		}
	}
	return nil
}

func (execCallAdapter) PrepareCall(env *callEnv, _ CallContext, _ string, params []byte) ([]byte, error) {
	var p execdecl.Params
	if len(params) > 0 && string(params) != "null" {
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, proto.NewError(proto.BAD_REQUEST, "exec params must be a JSON object")
		}
	}
	for i, arg := range p.Argv {
		if fileID, ok := proto.ParseFileRef(arg); ok {
			path, err := env.n.fetchInputFile(env, fileID)
			if err != nil {
				return nil, err
			}
			p.Argv[i] = path
		}
	}
	if env.n.cfg.DataDir == "" {
		return nil, proto.NewError(proto.BAD_REQUEST, "node data-dir required for exec calls")
	}
	return json.Marshal(p)
}

func (execCallAdapter) InvokeWithContext(inv Invoker, ctx CallContext, tool string, params []byte) ([]byte, error) {
	var p execdecl.Params
	if len(params) > 0 && string(params) != "null" {
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, proto.NewError(proto.BAD_REQUEST, "exec params must be a JSON object")
		}
	}
	wrapped, err := json.Marshal(execdecl.Internal{
		Params: p, LeaseDir: ctx.LeaseDir, LeaseID: ctx.LeaseID, DispatchID: ctx.DispatchID,
	})
	if err != nil {
		return nil, err
	}
	return inv.Invoke(tool, wrapped)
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
