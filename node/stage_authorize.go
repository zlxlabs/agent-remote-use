package node

import "github.com/zlxlabs/agent-remote-use/proto"

type authorizeStage struct{}

func (authorizeStage) name() string { return "authorize" }

func (authorizeStage) run(env *callEnv) error {
	if env.LeaseID == "" || env.Resource == "" {
		return proto.NewError(proto.LEASE_EXPIRED, "missing lease")
	}
	l, ok := env.n.lookupLease(env.LeaseID)
	if !ok || l.Resource != env.Resource || l.Device != env.Device {
		return proto.NewError(proto.LEASE_EXPIRED, "lease not valid on node")
	}
	return nil
}
