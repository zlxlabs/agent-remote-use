package node

import "github.com/zlxlabs/agent-remote-use/proto"

type authorizeStage struct{}

func (authorizeStage) name() string { return "authorize" }

func (authorizeStage) run(env *callEnv) error {
	if env.LeaseID == "" || env.Resource == "" {
		return proto.NewError(proto.LEASE_EXPIRED, "missing lease")
	}
	inv, _ := env.n.invoker(env.Resource)
	if adapter := callAdapterFor(inv, env.Resource); adapter != nil {
		if err := adapter.AuthorizeCall(env, callContext(env), env.Tool, env.Params); err != nil {
			return err
		}
	}
	// 复核与在途登记在同一把锁内：回收在锁内移除租约后，新调用进不来；
	// 已登记的调用若在启动上游前被回收标记，invoke 阶段拒绝启动。
	return env.n.beginInflight(env)
}

// wireHolds reports whether a granted resource belongs to the lease.
func wireHolds(l *proto.LeaseWire, resource string) bool {
	for _, r := range l.Resources {
		if r == resource {
			return true
		}
	}
	return false
}
