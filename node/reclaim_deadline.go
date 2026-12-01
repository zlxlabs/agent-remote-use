package node

import (
	"context"
	"fmt"
	"time"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// Both cutoffs are anchored at entry: drain is when abort is allowed to start,
// hard is the sole deadline for cancel, cleanup and every subsequent step.
func (n *Node) reclaimDeadline(start time.Time) (context.Context, context.CancelFunc) {
	return context.WithDeadline(context.Background(), start.Add(n.drainTimeout()+n.abortGrace()))
}

func drainInflightUntil(ctx context.Context, pending []*inflightCall) bool {
	for _, ic := range pending {
		select {
		case <-ic.done:
		case <-ctx.Done():
			return false
		}
	}
	return ctx.Err() == nil
}

// Some adapters still have synchronous callbacks without context support, and
// filesystem calls cannot always be interrupted. Bound the node's wait even
// for those operations. Before returning a deadline error, publish any worker
// that can still touch the resource so a later clear cannot race it.
func (n *Node) reclaimStep(ctx context.Context, resources []string, operation func() error) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("reclaim deadline: %w", err)
	}
	done := make(chan error, 1)
	go func() {
		err := ctx.Err()
		if err == nil {
			err = operation()
		}
		n.opsMu.Lock()
		n.clearReclaimStragglerLocked(n.reclaimLeaseID(ctx), resources, done)
		done <- err
		n.opsMu.Unlock()
	}()
	select {
	case <-ctx.Done():
		// Share the lock with completion: either it has already published
		// the result, or it will see and remove this registration.
		n.opsMu.Lock()
		select {
		case <-done:
		default:
			n.noteReclaimStragglerLocked(n.reclaimLeaseID(ctx), resources, done)
		}
		n.opsMu.Unlock()
	case err := <-done:
		if ctx.Err() == nil {
			return err
		}
	}
	return fmt.Errorf("reclaim deadline: %w", ctx.Err())
}

// beginReclaimLocked reserves the resources for the entire round, including all
// waits. The caller holds opsMu while detecting and handling duplicates.
// Companion fs is keyed by lease: parallel browser leases share the resource
// name but each reclaim only cleans its own lease directory.
func (n *Node) beginReclaimLocked(resources []string, round *reclaimRound) error {
	leaseID := ""
	if round != nil {
		leaseID = round.command.LeaseID
	}
	for _, r := range resources {
		key := n.reclaimSlot(leaseID, r)
		if n.reclaimActive[key] != nil || len(n.reclaimStragglers[key]) != 0 {
			return proto.NewError(proto.BUSY, "previous reclaim operation is still running for "+r)
		}
	}
	for _, r := range resources {
		n.reclaimActive[n.reclaimSlot(leaseID, r)] = round
	}
	return nil
}

func (n *Node) endReclaimLocked(resources []string, leaseID string) {
	// A timed-out step registers its worker before returning to the round,
	// so dropping active here never leaves a still-running worker unguarded.
	for _, r := range resources {
		delete(n.reclaimActive, n.reclaimSlot(leaseID, r))
	}
}

// reclaimSlot keeps non-companion occupancy on the resource name. fs cleanup
// removes only this lease's directory, so another lease's fs reclaim must not
// see it as busy. The second consumer is the straggler map written by the
// same round.
func (n *Node) reclaimSlot(leaseID, resource string) string {
	if lease.IsCompanion(resource) && leaseID != "" {
		return "\x00lease:" + leaseID + ":" + resource
	}
	return resource
}

func (n *Node) noteReclaimStragglerLocked(leaseID string, resources []string, done <-chan error) {
	if n.reclaimStragglers == nil {
		n.reclaimStragglers = make(map[string]map[<-chan error]struct{})
	}
	for _, r := range resources {
		key := n.reclaimSlot(leaseID, r)
		if n.reclaimStragglers[key] == nil {
			n.reclaimStragglers[key] = make(map[<-chan error]struct{})
		}
		n.reclaimStragglers[key][done] = struct{}{}
	}
}

func (n *Node) clearReclaimStragglerLocked(leaseID string, resources []string, done <-chan error) {
	for _, r := range resources {
		key := n.reclaimSlot(leaseID, r)
		delete(n.reclaimStragglers[key], done)
		if len(n.reclaimStragglers[key]) == 0 {
			delete(n.reclaimStragglers, key)
		}
	}
}

type reclaimLeaseKey struct{}

// withReclaimLease pins the round's lease onto every step context. A timed-out
// fs worker must publish its straggler under that lease, not under whichever
// other lease happens to hold the shared resource name.
func withReclaimLease(ctx context.Context, leaseID string) context.Context {
	return context.WithValue(ctx, reclaimLeaseKey{}, leaseID)
}

func (n *Node) reclaimLeaseID(ctx context.Context) string {
	id, _ := ctx.Value(reclaimLeaseKey{}).(string)
	return id
}

// holdReclaimForTest parks one round after its slot is reserved. The field is
// read under opsMu and is nil outside tests, so two leases can overlap without
// a package-global hook or a sleep.
func (n *Node) holdReclaimForTest(leaseID string) {
	n.opsMu.Lock()
	pause := n.reclaimPause
	n.opsMu.Unlock()
	if pause != nil {
		pause(leaseID)
	}
}

type contextSessionCleaner interface {
	CleanupSessionContext(context.Context, string, string) error
}

func (n *Node) reclaimCleanup(ctx context.Context, cleaner SessionCleaner, leaseID, resource string) error {
	return n.reclaimStep(ctx, []string{resource}, func() error {
		if c, ok := cleaner.(contextSessionCleaner); ok {
			return c.CleanupSessionContext(ctx, leaseID, resource)
		}
		return cleaner.CleanupSession(leaseID, resource)
	})
}

// The call may observe its cancellation before CancelCallContext reaches the
// adapter. Carry the same reclaim context on both paths so whichever takes
// termination ownership spends the original deadline.
type reclaimCancelCause struct {
	error
	ctx context.Context
}

func (c reclaimCancelCause) Unwrap() error                   { return c.error }
func (c reclaimCancelCause) ReclaimContext() context.Context { return c.ctx }

type contextCallCanceler interface {
	CancelCallContext(context.Context, string) error
}

func (n *Node) reclaimCancelCall(ctx context.Context, c callCanceler, dispatchID, resource string) error {
	return n.reclaimStep(ctx, []string{resource}, func() error {
		if canceler, ok := c.(contextCallCanceler); ok {
			return canceler.CancelCallContext(ctx, dispatchID)
		}
		c.CancelCall(dispatchID)
		return nil
	})
}

func (n *Node) reclaimHealth(ctx context.Context, resources []string) (status, reason string, failed []string, err error) {
	// The worker owns its result until reclaimStep joins it. Never read it
	// on timeout, when the worker might still be inside a health callback.
	var s, r string
	var f []string
	if err := n.reclaimStep(ctx, resources, func() error {
		s, r, f = n.healthCheck(resources)
		return nil
	}); err != nil {
		return "", "", nil, err
	}
	return s, r, f, nil
}
