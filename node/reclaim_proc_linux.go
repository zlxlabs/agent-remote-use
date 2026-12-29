//go:build linux

package node

import (
	"context"

	"github.com/zlxlabs/agent-remote-use/adapter/exec"
)

func terminateOwnedProcessGroup(ctx context.Context, lp leaseProc) error {
	return exec.TerminateRecordedProcessGroup(ctx, lp.PID, lp.StartTime, lp.BootID)
}
