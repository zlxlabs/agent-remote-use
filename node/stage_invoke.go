package node

import "github.com/zlxlabs/agent-remote-use/proto"

type invokeStage struct{}

func (invokeStage) name() string { return "invoke" }

func (invokeStage) run(env *callEnv) error {
	// 无论是否被回收取消，收尾都要注销在途并 close(done)，回收才能等到终态。
	defer env.n.finishInflight(env.DispatchID)
	// 启动上游前在锁内核对：被回收取消的调用不再启动上游，返回 LEASE_EXPIRED。
	if err := env.n.markStarted(env.DispatchID); err != nil {
		return err
	}
	inv, ok := env.n.invoker(env.Resource)
	if !ok {
		return proto.NewError(proto.BAD_REQUEST, "no adapter for resource")
	}
	var out []byte
	var err error
	if adapter := callAdapterFor(inv, env.Resource); adapter != nil {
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
