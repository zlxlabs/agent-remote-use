package node

import (
	"context"
	"fmt"
	"time"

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
		for _, r := range resources {
			delete(n.reclaimStragglers[r], done)
			if len(n.reclaimStragglers[r]) == 0 {
				delete(n.reclaimStragglers, r)
			}
		}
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
			if n.reclaimStragglers == nil {
				n.reclaimStragglers = make(map[string]map[<-chan error]struct{})
			}
			for _, r := range resources {
				if n.reclaimStragglers[r] == nil {
					n.reclaimStragglers[r] = make(map[<-chan error]struct{})
				}
				n.reclaimStragglers[r][done] = struct{}{}
			}
		}
		n.opsMu.Unlock()
	case err := <-done:
		if ctx.Err() == nil {
			return err
		}
	}
	return fmt.Errorf("reclaim deadline: %w", ctx.Err())
}

// Admission covers the entire round, not just a running step: a reconnect
// can replay a reclaim before the original round reaches its deadline.
func (n *Node) beginReclaim(resources []string) error {
	n.opsMu.Lock()
	defer n.opsMu.Unlock()
	for _, r := range resources {
		if n.reclaimActive[r] || len(n.reclaimStragglers[r]) != 0 {
			return proto.NewError(proto.BUSY, "previous reclaim operation is still running for "+r)
		}
	}
	for _, r := range resources {
		n.reclaimActive[r] = true
	}
	return nil
}

func (n *Node) endReclaim(resources []string) {
	// A timed-out step registers its worker before returning to the round,
	// so dropping active here never leaves a still-running worker unguarded.
	n.opsMu.Lock()
	defer n.opsMu.Unlock()
	for _, r := range resources {
		delete(n.reclaimActive, r)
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
