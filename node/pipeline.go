package node

import (
	"context"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// CallContext contains node-trusted values that must never be taken from caller parameters.
type CallContext struct {
	LeaseID    string
	DispatchID string
	LeaseDir   string
	AllowExec  bool
	// DataDir 与 FSRoots 是节点设备配置快照（fs 适配器信封注入：pull 产物
	// 校验与 push 目标根限制都读它们），与 AllowExec 同源经 callContext 填充。
	DataDir string
	FSRoots []string
	ctx     context.Context // 传递给支持调用级取消的上游
}

type callAuthorizer interface {
	AuthorizeCall(env *callEnv, ctx CallContext, tool string, params []byte) error
}

type callPreparer interface {
	PrepareCall(env *callEnv, ctx CallContext, tool string, params []byte) ([]byte, error)
}

type contextInvoker interface {
	InvokeWithContext(inv Invoker, ctx CallContext, tool string, params []byte) ([]byte, error)
}

type callAdapter interface {
	callAuthorizer
	callPreparer
	contextInvoker
}

var callAdapters = make(map[string]callAdapter)

func registerCallAdapter(name string, adapter callAdapter) {
	callAdapters[name] = adapter
}

func callAdapterFor(inv Invoker, resource string) callAdapter {
	if declarer, ok := inv.(declSource); ok {
		if adapter := callAdapters[declarer.Decl().Name]; adapter != nil {
			return adapter
		}
	}
	return callAdapters[resource]
}

func callContext(env *callEnv) CallContext {
	return CallContext{
		LeaseID: env.LeaseID, DispatchID: env.DispatchID,
		LeaseDir: env.n.leaseDir(env.LeaseID), AllowExec: env.n.cfg.AllowExec,
		DataDir: env.n.cfg.DataDir, FSRoots: env.n.cfg.FSRoots, ctx: env.callCtx(),
	}
}

type callEnv struct {
	CallID     string
	DispatchID string
	LeaseID    string
	Device     string
	Resource   string
	Tool       string
	Params     []byte
	Result     []byte
	ctx        context.Context // 调用级取消，覆盖 prepare、invoke 和 finish
	n          *Node
}

func (env *callEnv) callCtx() context.Context {
	if env.ctx != nil {
		return env.ctx
	}
	return context.Background()
}

type stage interface {
	name() string
	run(*callEnv) error
}

type pipeline struct {
	stages []stage
}

func defaultPipeline() *pipeline {
	return &pipeline{stages: []stage{
		authorizeStage{},
		prepareStage{},
		invokeStage{},
		finishStage{},
	}}
}

func (p *pipeline) run(env *callEnv) error {
	// 在途登记覆盖 finish 上传：回收等 done 关闭后才删租约目录。
	defer env.n.finishInflight(env.DispatchID)
	for _, s := range p.stages {
		proto.Log(env.CallID, env.LeaseID, env.Device, "stage "+s.name())
		if err := s.run(env); err != nil {
			return err
		}
	}
	return nil
}
