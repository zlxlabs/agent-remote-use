//go:build linux

package exec

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestExecRejectsMissingPidfdBeforeStartingChild(t *testing.T) {
	dir := t.TempDir()
	a := New(dir)
	a.starterFactory = func() (procStarter, error) {
		return newLinuxProcStarter(func(int, int) (int, error) { return -1, unix.ENOSYS })
	}
	// The shell's first action would leave evidence if it ran. It exits
	// normally even on a regression, so the test cannot leak a child itself.
	marker := filepath.Join(dir, "child-started")
	_, err := a.Invoke("exec", testParams(dir, "sh", "-c", `printf started > "$1"`, "sh", marker))
	if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("command ran without pidfd support (stat %s: %v)", marker, statErr)
	}
	if !proto.Is(err, proto.INTERNAL) || !strings.Contains(err.Error(), "kernel does not support pidfd_open") {
		t.Fatalf("exec error = %v, want explicit unsupported-kernel error", err)
	}
}

func TestPidfdGroupSignalsOnlyOwnedMembers(t *testing.T) {
	start := func(pgid int) (*exec.Cmd, int) {
		t.Helper()
		cmd := exec.Command("sleep", "60")
		cmd.Dir = t.TempDir()
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: pgid}
		must(t, cmd.Start())
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			if cmd.ProcessState == nil {
				_ = cmd.Wait()
			}
		})
		fd, err := unix.PidfdOpen(cmd.Process.Pid, 0)
		must(t, err)
		t.Cleanup(func() { _ = unix.Close(fd) })
		return cmd, fd
	}
	live := func(fd int) bool {
		t.Helper()
		n, err := unix.Poll([]unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}, 0)
		must(t, err)
		return n == 0
	}

	old, staleFD := start(0)
	must(t, old.Process.Kill())
	_ = old.Wait()
	leader, leaderFD := start(0)
	_, memberFD := start(leader.Process.Pid)
	_, unrelatedFD := start(0)
	if live(staleFD) || !live(leaderFD) || !live(memberFD) || !live(unrelatedFD) {
		t.Fatal("invalid process fixture")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	identity, err := readProcStat(leader.Process.Pid)
	must(t, err)
	// Stand in for a reused number without forcing the kernel PID allocator:
	// numeric lookups see the new group, but the retained pidfd is the old one.
	err = terminatePidfdGroup(ctx, leader.Process.Pid, staleFD, identity.start, checkLeaderlessGroup)
	if err == nil || !strings.Contains(err.Error(), "without leader") || !live(leaderFD) || !live(memberFD) {
		t.Fatalf("unverified replacement group was not rejected intact: %v", err)
	}
	boot, err := processBootID()
	must(t, err)
	must(t, TerminateRecordedProcessGroup(ctx, leader.Process.Pid, identity.start, boot))
	if live(leaderFD) || live(memberFD) || !live(unrelatedFD) {
		t.Fatal("termination must kill the verified leader and member and leave the unrelated group alive")
	}
}
