package exec

import (
	"context"
	"errors"
)

// leaseStarter pairs a retained starter with the process record it published.
type leaseStarter struct {
	starter  procStarter
	procPath string
}

// groupKeeper is implemented by the Linux starter: it observes the leader's
// exit without reaping it, so the process group number stays reserved and the
// members that survive the call stay verifiable until the lease ends.
type groupKeeper interface {
	// observeExit blocks until the leader exits and records its status.
	observeExit() error
	// status returns the observed exit code and signal name.
	status() (exitCode int, signal string)
	// settle finalizes the call: an empty group drops the process record and
	// releases the leader, a group with live members keeps both for the
	// lease reclaim.
	settle(procPath string) error
	// closeOut reaps the unreaped leader once the record is gone.
	closeOut() error
}

func cleanupLeaseStarters(ctx context.Context, batch []leaseStarter) error {
	var batchErr error
	for _, s := range batch {
		if ctx.Err() != nil {
			batchErr = errors.Join(batchErr, ctx.Err())
			break
		}
		if err := s.starter.cleanup(ctx); err != nil {
			batchErr = errors.Join(batchErr, err)
			continue
		}
		// The group is empty now: the record must not outlive it.
		if err := removeLeaseProc(s.procPath); err != nil {
			batchErr = errors.Join(batchErr, err)
			continue
		}
		if keeper, ok := s.starter.(groupKeeper); ok {
			batchErr = errors.Join(batchErr, keeper.closeOut())
		}
	}
	return batchErr
}
