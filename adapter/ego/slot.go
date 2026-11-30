package ego

import (
	"context"

	egodecl "github.com/zlxlabs/agent-remote-use/adapter/ego/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

const maxEgoSlots = 16

// SlotCount returns the configured slot count; an unset slots means 1.
func SlotCount(p Profile) int {
	if p.Slots == nil {
		return 1
	}
	return *p.Slots
}

// Slot is a single-holder browser resource backed by the profile's shared ego instance.
type Slot struct {
	adapter *Adapter
	index   int
}

func (s *Slot) Resource() string { return s.adapter.resourceName(s.index) }

func (s *Slot) Decl() proto.AdapterDecl {
	d := egodecl.Declaration
	d.Resource = s.Resource()
	d.Actions = append([]proto.ActionDecl(nil), d.Actions...)
	return d
}

func (s *Slot) Start() error  { return s.adapter.Start() }
func (s *Slot) Close() error  { return s.adapter.Close() }
func (s *Slot) Health() error { return s.adapter.Health() }

// InvokeContext invokes the default slot with the caller's cancellation signal.
func (a *Adapter) InvokeContext(ctx context.Context, tool string, raw []byte) ([]byte, error) {
	return a.invokeSlot(ctx, 0, tool, raw)
}

func (s *Slot) Invoke(tool string, params []byte) ([]byte, error) {
	return s.InvokeContext(context.Background(), tool, params)
}

// InvokeContext keeps the node's cancellation signal even before CancelCall can find the dispatch.
func (s *Slot) InvokeContext(ctx context.Context, tool string, params []byte) ([]byte, error) {
	return s.adapter.invokeSlot(ctx, s.index, tool, params)
}

func (s *Slot) CancelCall(dispatchID string) bool { return s.adapter.CancelCall(dispatchID) }
func (s *Slot) LeaseGranted(leaseID string)       { s.adapter.grantLease(s.index, leaseID) }
func (s *Slot) LeaseReleased(leaseID string)      { s.adapter.releaseLease(s.index, leaseID) }

func (s *Slot) CleanupSession(leaseID, resource string) error {
	if resource != s.Resource() {
		return proto.NewError(proto.BAD_REQUEST, "ego cleanup resource does not match profile")
	}
	return s.adapter.cleanupSlot(s.index, leaseID)
}

// OpenSlots returns one single-holder slot per configured slot; every slot shares one instance.
func OpenSlots(a *Adapter) []*Slot {
	out := make([]*Slot, SlotCount(a.cfg.Profile))
	for i := range out {
		out[i] = &Slot{adapter: a, index: i}
	}
	return out
}
