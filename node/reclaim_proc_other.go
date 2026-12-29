//go:build !linux

package node

import (
	"context"
	"fmt"
)

func terminateOwnedProcessGroup(ctx context.Context, lp leaseProc) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return fmt.Errorf("cannot confirm ownership of pid %d on this platform", lp.PID)
}
