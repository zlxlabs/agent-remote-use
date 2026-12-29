//go:build !windows

package proctree

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Starter owns the process group and, on Linux, pins the leader identity.
type Starter struct {
	pid      int
	leader   *os.File
	identity *os.Root
	mu       sync.Mutex
	// Linux: the retained zombie reserves the group number until lease cleanup.
	retained bool
	released bool
	exitCode int
	signal   string
}

func (p *Starter) BeforeStart(cmd *exec.Cmd) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return nil
}

// RetainForLease transfers cleanup ownership to the lease on Linux.
func (p *Starter) RetainForLease() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	p.mu.Lock()
	p.retained = true
	p.mu.Unlock()
	return true
}

func (p *Starter) SignalOf(ps *os.ProcessState) string {
	ws, ok := ps.Sys().(syscall.WaitStatus)
	if ok && ws.Signaled() {
		return ws.Signal().String()
	}
	return ""
}

// Zombie members cannot execute and may be waiting for PID 1.
func waitProcessGroup(ctx context.Context, pgid int) error {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		live, err := ProcessGroupHasLiveMembersContext(ctx, pgid)
		if err != nil || !live {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for process group %d: %w", pgid, ctx.Err())
		case <-ticker.C:
		}
	}
}

// ProcessGroupHasLiveMembers 不把僵尸算作仍可运行的成员。
func ProcessGroupHasLiveMembers(pgid int) (bool, error) {
	return ProcessGroupHasLiveMembersContext(context.Background(), pgid)
}

func ProcessGroupHasLiveMembersContext(ctx context.Context, pgid int) (bool, error) {
	out, err := exec.CommandContext(ctx, "ps", "-axo", "pgid=,stat=").Output()
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if err != nil {
		return false, fmt.Errorf("inspect process group %d: %w", pgid, err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		group, err := strconv.Atoi(fields[0])
		if err != nil {
			return false, fmt.Errorf("inspect process group: invalid ps output")
		}
		if group == pgid && !strings.HasPrefix(fields[1], "Z") {
			return true, nil
		}
	}
	return false, nil
}
