package node

import "github.com/zlxlabs/agent-remote-use/proto"

// CallContext contains node-trusted values that must never be taken from caller parameters.
type CallContext struct {
	LeaseID    string
	DispatchID string
	LeaseDir   string
	AllowExec  bool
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
	n          *Node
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
	for _, s := range p.stages {
		proto.Log(env.CallID, env.LeaseID, env.Device, "stage "+s.name())
		if err := s.run(env); err != nil {
			return err
		}
	}
	return nil
}
