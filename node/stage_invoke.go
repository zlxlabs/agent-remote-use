package node

import "github.com/zlxlabs/agent-remote-use/proto"

type invokeStage struct{}

func (invokeStage) name() string { return "invoke" }

func (invokeStage) run(env *callEnv) error {
	inv, ok := env.n.invoker(env.Resource)
	if !ok {
		return proto.NewError(proto.BAD_REQUEST, "no adapter for resource")
	}
	adapter := callAdapterFor(inv, env.Resource)
	if err := env.n.markStarted(env); err != nil {
		return err
	}
	var out []byte
	var err error
	if adapter != nil {
		out, err = adapter.InvokeWithContext(inv, callContext(env), env.Tool, env.Params)
	} else {
		out, err = inv.Invoke(env.Tool, env.Params)
	}
	if err != nil {
		return err
	}
	env.Result = out
	return nil
}
