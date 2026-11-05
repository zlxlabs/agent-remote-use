package node

import "github.com/zlxlabs/agent-remote-use/proto"

type invokeStage struct{}

func (invokeStage) name() string { return "invoke" }

func (invokeStage) run(env *callEnv) error {
	inv, ok := env.n.invoker(env.Resource)
	if !ok {
		return proto.NewError(proto.BAD_REQUEST, "no adapter for resource")
	}
	out, err := inv.Invoke(env.Tool, env.Params)
	if err != nil {
		return err
	}
	env.Result = out
	return nil
}
