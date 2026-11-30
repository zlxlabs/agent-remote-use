package node

import (
	"context"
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
	if c, ok := inv.(interface {
		InvokeContext(context.Context, string, []byte) ([]byte, error)
	}); ok {
		return c.InvokeContext(ctx.ctx, tool, wrapped)
	}
	return inv.Invoke(tool, wrapped)
}

// callCanceler 是已启动调用的适配器级取消入口。
type callCanceler interface{ CancelCall(dispatchID string) bool }

// handleCallCancel 与租约回收共用在途取消转换；已结束的调用幂等忽略。
func (n *Node) handleCallCancel(msg proto.WSMessage) {
	n.opsMu.Lock()
	ic := n.inflight[msg.DispatchID]
	n.opsMu.Unlock()
	if ic != nil {
		n.cancelInflight(ic, callCanceled())
	}
}
