package node

import "github.com/zlxlabs/agent-remote-use/proto"

type authorizeStage struct{}

func (authorizeStage) name() string { return "authorize" }

func (authorizeStage) run(env *callEnv) error {
	if env.LeaseID == "" || env.Resource == "" {
		return proto.NewError(proto.LEASE_EXPIRED, "missing lease")
	}
	l, ok := env.n.lookupLease(env.LeaseID)
	if !ok || l.Device != env.Device || !wireHolds(l, env.Resource) {
		return proto.NewError(proto.LEASE_EXPIRED, "lease not valid on node")
	}
	return nil
}

// wireHolds 兼容单资源时期的旧推送（Resources 为空时回退读 Resource）。
func wireHolds(l proto.LeaseWire, resource string) bool {
	if len(l.Resources) == 0 {
		return l.Resource == resource
	}
	for _, r := range l.Resources {
		if r == resource {
			return true
		}
	}
	return false
}
