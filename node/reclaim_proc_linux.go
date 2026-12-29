//go:build linux

package node

import (
	"context"

	"github.com/zlxlabs/agent-remote-use/internal/proctree"
)

func terminateOwnedProcessGroup(ctx context.Context, lp leaseProc) error {
	return proctree.TerminateRecordedProcessGroup(ctx, lp.PID, lp.StartTime, lp.BootID)
}
