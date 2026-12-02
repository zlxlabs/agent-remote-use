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
	staleIdentity, err := openProcIdentity(old.Process.Pid)
	must(t, err)
	t.Cleanup(func() { _ = staleIdentity.Close() })
	must(t, old.Process.Kill())
	_ = old.Wait()
	leader, leaderFD := start(0)
	_, memberFD := start(leader.Process.Pid)
	unrelated, unrelatedFD := start(0)
	if live(staleFD) || !live(leaderFD) || !live(memberFD) || !live(unrelatedFD) {
		t.Fatal("invalid process fixture")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	identity, err := readProcStat(leader.Process.Pid)
	must(t, err)
	// Numeric lookups see a different group but both handles point to the
	// reaped leader. The pinned stat must not resolve the replacement.
	err = terminatePidfdGroup(ctx, leader.Process.Pid, staleFD, identity.start, checkLeaderlessGroup, func() (procStat, error) {
		return readPinnedProcStat(staleIdentity, leader.Process.Pid)
	})
	if err == nil || !strings.Contains(err.Error(), "without leader") || !live(leaderFD) || !live(memberFD) {
		t.Fatalf("unverified replacement group was not rejected intact: %v", err)
	}
	for _, tc := range []struct {
		name      string
		afterOpen bool
		err       error
	}{
		{name: "stat entry disappears", err: unix.ESRCH},
		{name: "opened entry disappears", afterOpen: true, err: unix.ESRCH},
		{name: "inspection denied", err: unix.EACCES},
		{name: "recheck denied", afterOpen: true, err: unix.EACCES},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := 0
			pgid := leader.Process.Pid
			fds, err := snapshotGroup(ctx, pgid, func(pid int) (procStat, error) {
				if pid != unrelated.Process.Pid {
					return readProcStat(pid)
				}
				reads++
				if tc.afterOpen && reads == 1 {
					// Make the first observation select this entry for a pidfd
					// open, then simulate disappearance/failure at recheck.
					return procStat{group: pgid}, nil
				}
				return procStat{}, &os.PathError{Op: "read", Path: "/proc/stat-fixture", Err: tc.err}
			})
			defer func() {
				for _, fd := range fds {
					_ = unix.Close(fd)
				}
			}()
			if reads == 0 || (tc.afterOpen && reads != 2) {
				t.Fatalf("stat fault was not reached: reads=%d", reads)
			}
			if tc.err == unix.ESRCH {
				if err != nil || len(fds) != 1 {
					t.Fatalf("snapshot after vanished entry: got %d members, err=%v; want just the live member", len(fds), err)
				}
			} else if !errors.Is(err, tc.err) {
				t.Fatalf("snapshot error = %v, want real inspection failure %v", err, tc.err)
			}
		})
	}

	boot, err := processBootID()
	must(t, err)
	must(t, TerminateRecordedProcessGroup(ctx, leader.Process.Pid, identity.start, boot))
	if live(leaderFD) || live(memberFD) || !live(unrelatedFD) {
		t.Fatal("termination must kill the verified leader and member and leave the unrelated group alive")
	}
}

// A pinned stat read proves that the group leader has not been reaped.
// A vanished entry must enter leaderless confirmation; a failed inspection
// must still be reported as an error.
func TestTerminatePidfdGroupTreatsVanishedLeaderStatAsLeaderless(t *testing.T) {
	cmd := exec.Command("sleep", "60")
	cmd.Dir = t.TempDir()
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
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	for _, tc := range []struct {
		name           string
		err            error
		wantLeaderless bool
	}{
		{name: "leader entry vanished", err: &os.PathError{Op: "read", Path: "/proc/stat-fixture", Err: os.ErrNotExist}, wantLeaderless: true},
		{name: "leader task exited", err: &os.PathError{Op: "read", Path: "/proc/stat-fixture", Err: unix.ESRCH}, wantLeaderless: true},
		{name: "inspection denied", err: &os.PathError{Op: "read", Path: "/proc/stat-fixture", Err: unix.EACCES}, wantLeaderless: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sentinel := errors.New("leaderless confirmation requested")
			calls := 0
			leaderless := func(context.Context, int) error {
				calls++
				return sentinel
			}
			err := terminatePidfdGroup(ctx, cmd.Process.Pid, fd, "", leaderless, func() (procStat, error) {
				return procStat{}, tc.err
			})
			if tc.wantLeaderless {
				if !errors.Is(err, sentinel) || calls != 1 {
					t.Fatalf("leader stat failure %v did not enter the leaderless branch: err=%v calls=%d", tc.err, err, calls)
				}
				return
			}
			if calls != 0 || !errors.Is(err, tc.err) {
				t.Fatalf("leader stat failure %v was not reported as an inspection failure: err=%v calls=%d", tc.err, err, calls)
			}
		})
	}
}

// 中止分支（身份发布失败或回收抢跑且清理成功）必须关掉 Linux 启动器持有的
// pidfd 与 /proc 身份两个 fd：retained 让 release() 不再兜底，漏关就是每次
// 中止调用漏 2 个 fd（#449 C6）。改坏 exec.go 的中止分支（改回只删记录、
// 不 closeOut）会红：调用前后打开的 fd 数不再相等。
func TestAbortedCallClosesStarterHandles(t *testing.T) {
	dir := t.TempDir()
	a := New(dir)
	a.starterFactory = func() (procStarter, error) {
		starter, err := newProcStarter()
		if err != nil {
			return nil, err
		}
		// 身份发布失败：真实启动器已持有 leader 句柄。
		return &unidentifiedStarter{posixProcStarter: starter}, nil
	}
	before := openFDCount(t)
	for i := 0; i < 3; i++ {
		_, err := a.Invoke("exec", testParams(dir, "sh", "-c", "exit 0"))
		if !proto.Is(err, proto.INTERNAL) || !strings.Contains(err.Error(), "publish process record") {
			t.Fatalf("aborted call error = %v, want publish failure", err)
		}
	}
	if after := openFDCount(t); after != before {
		t.Fatalf("open fds %d -> %d after aborted calls, want no leak", before, after)
	}
}

// 正常返回路径同样不得漏 fd：Linux 全程用 pidfd 回收 leader，从不调 cmd.Wait，
// 所以 os.Process 在 Start 时拿到的 pidfd 必须显式释放（#449 C6）。改坏
// exec.go 的 defer Release 会红：每次调用多出一个 fd。
func TestCompletedCallClosesStarterHandles(t *testing.T) {
	dir := t.TempDir()
	a := New(dir)
	before := openFDCount(t)
	for i := 0; i < 3; i++ {
		if _, err := a.Invoke("exec", testParams(dir, "sh", "-c", "exit 0")); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	if after := openFDCount(t); after != before {
		t.Fatalf("open fds %d -> %d after completed calls, want no leak", before, after)
	}
}

// unidentifiedStarter 让身份发布失败，句柄打开与关闭仍走真实 Linux 启动器。
type unidentifiedStarter struct{ *posixProcStarter }

func (s *unidentifiedStarter) leaseProcJSON() string { return "" }

func openFDCount(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}
