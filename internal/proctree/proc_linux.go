//go:build linux

package proctree

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func NewStarter() (*Starter, error) {
	return NewLinuxStarter(unix.PidfdOpen)
}

// NewLinuxStarter probes pidfd support before fork. An injected probe lets
// the adapter verify how it handles an unsupported kernel before starting a command.
func NewLinuxStarter(openPidfd func(int, int) (int, error)) (*Starter, error) {
	// Probe before fork: killing a started leader alone cannot safely rule out
	// children it may already have spawned when pidfd_open is unavailable.
	fd, err := openPidfd(os.Getpid(), 0)
	if errors.Is(err, unix.ENOSYS) {
		return nil, proto.NewError(proto.INTERNAL, "kernel does not support pidfd_open (Linux 5.3 or newer required)")
	}
	if err != nil {
		return nil, fmt.Errorf("probe pidfd_open before process start: %w", err)
	}
	if err := unix.Close(fd); err != nil {
		return nil, fmt.Errorf("close pidfd_open probe: %w", err)
	}
	return &Starter{}, nil
}

func (p *Starter) AfterStart(cmd *exec.Cmd) error {
	// Wait has not started, so both handles identify the same child even
	// if it has already exited. Keep the proc directory, not just its name.
	pid := cmd.Process.Pid
	identity, err := openProcIdentity(pid)
	if err != nil {
		return fmt.Errorf("open exec leader identity: %w", err)
	}
	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		_ = identity.Close()
		return fmt.Errorf("open exec leader pidfd: %w", err)
	}
	p.pid = pid
	p.mu.Lock()
	p.identity, p.leader = identity, os.NewFile(uintptr(fd), "exec leader pidfd")
	p.mu.Unlock()
	return nil
}

// Release drops the leader handles. A retained starter keeps them until the
// lease cleanup proves the group empty.
func (p *Starter) Release() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.leader == nil {
		return
	}
	if p.retained && !p.released {
		return
	}
	_ = p.leader.Close()
	_ = p.identity.Close()
	p.leader, p.identity = nil, nil
}

// Terminate kills the verified members of the group through their own
// handles. The lock keeps the leader handles alive for the whole operation.
func (p *Starter) Terminate(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.leader == nil {
		return nil
	}
	conn, err := p.leader.SyscallConn()
	if err != nil {
		return err
	}
	var terminateErr error
	err = conn.Control(func(fd uintptr) {
		terminateErr = terminatePidfdGroup(ctx, p.pid, int(fd), "", waitLeaderlessGroup, func() (procStat, error) {
			return readPinnedProcStat(p.identity, p.pid)
		})
	})
	return errors.Join(err, terminateErr)
}

// Cleanup terminates the group that survived the call. The unreaped leader is
// released by CloseOut once the process record is gone.
func (p *Starter) Cleanup(ctx context.Context) error {
	p.mu.Lock()
	released := p.released
	p.mu.Unlock()
	if released {
		return nil
	}
	return p.Terminate(ctx)
}

// TerminateRecordedProcessGroup terminates a group from a persisted Linux identity.
// A missing leader is not sufficient evidence that its descendants are gone.
func TerminateRecordedProcessGroup(ctx context.Context, pid int, start, boot string) error {
	if pid <= 0 || start == "" {
		return errors.New("incomplete Linux process group identity")
	}
	if boot != "" {
		current, err := processBootID()
		if err != nil {
			return err
		}
		if boot != current {
			return fmt.Errorf("cannot confirm ownership of pid %d (boot ID mismatch)", pid)
		}
	}
	return openAndTerminateGroup(ctx, pid, start)
}

// TerminateProcessGroup expects ego to validate its profile and start-time
// identity before calling. Persisted node records use TerminateRecordedProcessGroup.
func TerminateProcessGroup(pid int) error {
	ctx, cancel := context.WithTimeout(context.Background(), ExitTimeout)
	defer cancel()
	return openAndTerminateGroup(ctx, pid, "")
}

func openAndTerminateGroup(ctx context.Context, pid int, start string) error {
	if pid <= 0 {
		return fmt.Errorf("invalid process group %d", pid)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	identity, err := openProcIdentity(pid)
	if procStatGone(err) {
		return checkLeaderlessGroup(ctx, pid)
	}
	if err != nil {
		return fmt.Errorf("open group leader identity: %w", err)
	}
	defer identity.Close()
	fd, err := unix.PidfdOpen(pid, 0)
	if errors.Is(err, unix.ESRCH) || errors.Is(err, unix.EINVAL) {
		return checkLeaderlessGroup(ctx, pid)
	}
	if err != nil {
		return fmt.Errorf("open group leader pidfd: %w", err)
	}
	defer unix.Close(fd)
	return terminatePidfdGroup(ctx, pid, fd, start, checkLeaderlessGroup, func() (procStat, error) {
		return readPinnedProcStat(identity, pid)
	})
}

// readLeaderStat reads from the identity directory opened before the pidfd.
// Reading it again after the snapshot proves the original leader was not
// reaped during capture, even if it was a zombie throughout. The reader
// also lets tests distinguish a vanished stat from an inspection failure.
func terminatePidfdGroup(ctx context.Context, pid, leader int, start string, leaderless func(context.Context, int) error, readLeaderStat func() (procStat, error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	stat, err := readLeaderStat()
	if procStatGone(err) {
		return leaderless(ctx, pid)
	}
	if err != nil {
		return err
	}
	if start != "" && stat.start != start {
		return fmt.Errorf("pid %d reused (start time mismatch)", pid)
	}
	if stat.group != pid {
		return fmt.Errorf("pid %d is not the recorded group leader", pid)
	}
	fds, err := snapshotGroup(ctx, pid, readProcStat)
	defer func() {
		for _, fd := range fds {
			_ = unix.Close(fd)
		}
	}()
	if err != nil {
		return err
	}
	// A numeric PID can be reused after reap, even while its pidfd and
	// proc directory are open. The pinned stat would then no longer read.
	stat, err = readLeaderStat()
	if procStatGone(err) {
		return leaderless(ctx, pid)
	}
	if err != nil {
		return err
	}
	if stat.group != pid {
		return fmt.Errorf("pid %d left the process group during capture", pid)
	}
	for _, fd := range append([]int{leader}, fds...) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0); err != nil && !errors.Is(err, unix.ESRCH) {
			return fmt.Errorf("signal process in group %d: %w", pid, err)
		}
	}
	// A fork concurrent with the snapshot can leave a live member. Observe
	// that as a failure at the deadline; do not resnapshot/retry the signal.
	return waitProcessGroup(ctx, pid)
}

// Opening a vanished /proc entry can fail with ENOENT; reading an already
// opened stat file can instead fail with ESRCH if its task exited meanwhile.
func procStatGone(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, unix.ESRCH)
}

func snapshotGroup(ctx context.Context, pgid int, readStat func(int) (procStat, error)) (fds []int, err error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return fds, err
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 || pid == pgid {
			continue
		}
		stat, err := readStat(pid)
		if procStatGone(err) {
			continue
		}
		if err != nil {
			return fds, err
		}
		if stat.group != pgid || stat.state == "Z" {
			continue
		}
		fd, err := unix.PidfdOpen(pid, 0)
		if errors.Is(err, unix.ESRCH) {
			continue
		}
		if err != nil {
			return fds, err
		}
		// Recheck after opening the handle. If the handle's task exited
		// before this read, any subsequent signal can only reach that dead
		// task, not the PID's new occupant.
		stat, err = readStat(pid)
		if err == nil && stat.group == pgid {
			fds = append(fds, fd)
			continue
		}
		_ = unix.Close(fd)
		if err != nil && !procStatGone(err) {
			return fds, err
		}
	}
	return fds, nil
}

// A ProcessTree caller can reap the leader before Close. Preserve its bounded
// exit observation without authorizing signals to any leaderless members.
func waitLeaderlessGroup(ctx context.Context, pgid int) error {
	if err := waitProcessGroup(ctx, pgid); err != nil {
		return fmt.Errorf("cannot confirm exit of process group %d without leader: %w", pgid, err)
	}
	return nil
}

func checkLeaderlessGroup(ctx context.Context, pgid int) error {
	live, err := ProcessGroupHasLiveMembersContext(ctx, pgid)
	if err == nil && live {
		return fmt.Errorf("cannot confirm ownership of live process group %d without leader", pgid)
	}
	return err
}

type procStat struct {
	start string
	state string
	group int
}

func readProcStat(pid int) (procStat, error) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return procStat{}, err
	}
	return parseProcStat(pid, b)
}

func parseProcStat(pid int, b []byte) (procStat, error) {
	// comm can contain parentheses; after its last ')' come state (3),
	// ppid (4), pgrp (5), ... starttime (22).
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return procStat{}, fmt.Errorf("invalid /proc/%d/stat", pid)
	}
	fields := strings.Fields(s[i+1:])
	if len(fields) < 20 {
		return procStat{}, fmt.Errorf("invalid /proc/%d/stat", pid)
	}
	group, err := strconv.Atoi(fields[2])
	return procStat{start: fields[19], state: fields[0], group: group}, err
}

func (p *Starter) LeaseProcJSON() string {
	stat, err := readPinnedProcStat(p.identity, p.pid)
	if err != nil {
		return ""
	}
	boot, err := processBootID()
	if err != nil {
		return ""
	}
	b, err := json.Marshal(leaseProc{PID: p.pid, StartTime: stat.start, BootID: boot})
	if err != nil {
		return ""
	}
	return string(b)
}

func processBootID() (string, error) {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(b))
	if id == "" {
		return "", errors.New("empty Linux boot ID")
	}
	return id, nil
}

type leaseProc struct {
	PID       int    `json:"pid"`
	StartTime string `json:"start_time"`
	BootID    string `json:"boot_id"`
}
