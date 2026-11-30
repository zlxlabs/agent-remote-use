package node

import (
	"context"
	"fmt"
	"time"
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
// for those operations. Never launch a later step on deadline expiry.
func reclaimStep(ctx context.Context, operation func() error) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("reclaim deadline: %w", err)
	}
	done := make(chan error, 1)
	go func() {
		if ctx.Err() != nil {
			done <- ctx.Err()
			return
		}
		done <- operation()
	}()
	select {
	case <-ctx.Done():
	case err := <-done:
		if ctx.Err() == nil {
			return err
		}
	}
	return fmt.Errorf("reclaim deadline: %w", ctx.Err())
}

type contextSessionCleaner interface {
	CleanupSessionContext(context.Context, string, string) error
}

func reclaimCleanup(ctx context.Context, cleaner SessionCleaner, leaseID, resource string) error {
	return reclaimStep(ctx, func() error {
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

func reclaimCancelCall(ctx context.Context, c callCanceler, dispatchID string) error {
	return reclaimStep(ctx, func() error {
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
	if err := reclaimStep(ctx, func() error {
		s, r, f = n.healthCheck(resources)
		return nil
	}); err != nil {
		return "", "", nil, err
	}
	return s, r, f, nil
}
