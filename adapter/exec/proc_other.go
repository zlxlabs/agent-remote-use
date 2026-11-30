//go:build !linux && !windows

package exec

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"syscall"
)

func newProcStarter() (*posixProcStarter, error) { return &posixProcStarter{}, nil }

// TerminateProcessGroup is the legacy entry point used by ego on Unix.
func TerminateProcessGroup(pid int) error {
	if pid <= 0 {
		return fmt.Errorf("invalid process group %d", pid)
	}
	ctx, cancel := context.WithTimeout(context.Background(), processExitTimeout)
	defer cancel()
	return (&posixProcStarter{pid: pid}).cleanup(ctx)
}

func (p *posixProcStarter) afterStart(cmd *exec.Cmd) error {
	p.pid = cmd.Process.Pid
	return nil
}

func (p *posixProcStarter) release() {}

func (p *posixProcStarter) terminate(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.pid > 0 {
		if err := syscall.Kill(-p.pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			return err
		}
	}
	return nil
}

func (p *posixProcStarter) cleanup(ctx context.Context) error {
	if err := p.terminate(ctx); err != nil || p.pid <= 0 {
		return err
	}
	return waitProcessGroup(ctx, p.pid)
}

func (p *posixProcStarter) leaseProcJSON() string { return "" }
