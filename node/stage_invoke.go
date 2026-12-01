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
	ctx := callContext(env)
	upstreamCtx, err := env.n.markStarted(env)
	if err != nil {
		return err
	}
	ctx.ctx = upstreamCtx
	var out []byte
	if _, isFS := adapter.(fsCallAdapter); isFS && env.Tool == "push" {
		out, err = invokeFS(inv, ctx, env.Tool, env.Params, func() error {
			return env.n.claimFSPushCommit(env.DispatchID, upstreamCtx)
		})
	} else if adapter != nil {
		out, err = adapter.InvokeWithContext(inv, ctx, env.Tool, env.Params)
	} else {
		out, err = inv.Invoke(env.Tool, env.Params)
	}
	if cancelErr := env.n.markReturned(env); cancelErr != nil {
		return cancelErr
	}
	if err != nil {
		return err
	}
	env.Result = out
	return nil
}
