//go:build linux

package exec

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

type deadlineSignalContext struct {
	context.Context
	expired <-chan struct{}
}

func (c deadlineSignalContext) Done() <-chan struct{} { return c.expired }

func (c deadlineSignalContext) Err() error {
	select {
	case <-c.expired:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func TestProcessTreeCloseConfirmsNaturalExitAfterLeader(t *testing.T) {
	for _, tc := range []struct {
		name            string
		member, release bool
	}{
		{name: "already empty"},
		{name: "member exits after first observation", member: true, release: true},
		{name: "member never exits", member: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			read, write, err := os.Pipe()
			must(t, err)
			defer read.Close()
			defer write.Close()
			leader := exec.Command("sh", "-c", "read -r _; exit 0")
			leader.Dir, leader.Stdin = dir, read
			tree, err := StartProcessTree(leader)
			must(t, err)
			t.Cleanup(func() { _ = tree.Close() })

			var member *exec.Cmd
			var gate string
			if tc.member {
				gate = filepath.Join(dir, "member-exit")
				must(t, unix.Mkfifo(gate, 0o600))
				member = exec.Command("sh", "-c", `read -r _ < "$1"`, "sh", gate)
				member.Dir = dir
				member.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: leader.Process.Pid}
				must(t, member.Start())
				t.Cleanup(func() {
					if member.ProcessState == nil {
						_ = member.Process.Kill()
						_ = member.Wait()
					}
				})
			}
			var psOutput, psNotify string
			if tc.member {
				// Use real ps output. On the first observation, either release
				// the member or notify the test to expire the bounded context
				// only after ps has captured it as live. The exact ordering is
				// independent of process scheduling.
				ps, err := exec.LookPath("ps")
				must(t, err)
				t.Setenv("REAL_PS", ps)
				t.Setenv("PS_OBSERVED", filepath.Join(dir, "observed"))
				if tc.release {
					t.Setenv("MEMBER_GATE", gate)
				} else {
					psOutput = filepath.Join(dir, "ps.out")
					psNotify = filepath.Join(dir, "ps-notify")
					must(t, unix.Mkfifo(psNotify, 0o600))
					t.Setenv("PS_OUTPUT", psOutput)
					t.Setenv("PS_NOTIFY", psNotify)
				}
				const script = `#!/bin/sh
set -eu
[ "$#" = 2 ] && [ "$1" = -axo ] && [ "$2" = pgid=,stat= ] || exit 42
out="$("$REAL_PS" "$@")"
printf '%s\n' "$out"
if [ ! -e "$PS_OBSERVED" ]; then
  if [ -n "${PS_OUTPUT:-}" ]; then
    printf '%s\n' "$out" > "$PS_OUTPUT"
  fi
  : > "$PS_OBSERVED"
  if [ -n "${MEMBER_GATE:-}" ]; then
    printf 'exit\n' > "$MEMBER_GATE"
  fi
  if [ -n "${PS_NOTIFY:-}" ]; then
    printf 'ok\n' > "$PS_NOTIFY"
  fi
fi
`
				must(t, os.WriteFile(filepath.Join(dir, "ps"), []byte(script), 0o700))
				t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
			}

			must(t, write.Close())
			select {
			case <-tree.Done():
			case <-time.After(5 * time.Second):
				t.Fatal("group leader did not exit")
			}
			must(t, tree.WaitErr())
			if !tc.member || tc.release {
				must(t, tree.Close())
				if member != nil {
					// A blind PGID kill would also make the group empty, but
					// it would not let this member exit normally.
					must(t, member.Wait())
				}
				return
			}
			notifyF, err := os.OpenFile(psNotify, os.O_RDWR, 0)
			must(t, err)
			notifyCh := make(chan string, 1)
			go func() {
				line, _ := bufio.NewReader(notifyF).ReadString('\n')
				notifyCh <- line
			}()
			t.Cleanup(func() {
				_, _ = notifyF.WriteString("done\n")
				_ = notifyF.Close()
			})

			expired := make(chan struct{})
			ctx := deadlineSignalContext{Context: context.Background(), expired: expired}
			closeErrCh := make(chan error, 1)
			go func() { closeErrCh <- tree.closeContext(ctx) }()

			select {
			case msg := <-notifyCh:
				if msg != "ok\n" {
					t.Fatalf("unexpected ps observation signal: %q", msg)
				}
			case err := <-closeErrCh:
				t.Fatalf("closeContext returned before ps observed live member: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("ps did not observe live member")
			}
			rawPS, err := os.ReadFile(psOutput)
			must(t, err)
			wantPGID := strconv.Itoa(leader.Process.Pid)
			sawLive := false
			for _, line := range strings.Split(string(rawPS), "\n") {
				fields := strings.Fields(line)
				if len(fields) >= 2 && fields[0] == wantPGID && !strings.HasPrefix(fields[1], "Z") {
					sawLive = true
					break
				}
			}
			if !sawLive {
				t.Fatalf("ps snapshot did not capture live member for pgid %s:\n%s", wantPGID, rawPS)
			}
			close(expired)
			if err := <-closeErrCh; !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("Close = %v, want deadline error with an unverified live member", err)
			}
			fd, err := unix.PidfdOpen(member.Process.Pid, 0)
			must(t, err)
			defer unix.Close(fd)
			ready, err := unix.Poll([]unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}, 0)
			must(t, err)
			if ready != 0 {
				t.Fatal("Close signaled a group member after the leader exited")
			}
		})
	}
}
