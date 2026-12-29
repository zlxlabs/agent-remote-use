//go:build linux

package exec

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/zlxlabs/agent-remote-use/internal/proctree"
)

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
			tree, err := proctree.StartProcessTree(leader)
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
			if tc.release {
				// Use real ps output. On the first observation, release the
				// member only after ps has captured it as live. The exact
				// ordering is independent of process scheduling.
				ps, err := exec.LookPath("ps")
				must(t, err)
				t.Setenv("REAL_PS", ps)
				t.Setenv("MEMBER_GATE", gate)
				t.Setenv("PS_OBSERVED", filepath.Join(dir, "observed"))
				const script = `#!/bin/sh
set -eu
[ "$#" = 2 ] && [ "$1" = -axo ] && [ "$2" = pgid=,stat= ] || exit 42
"$REAL_PS" "$@"
if [ ! -e "$PS_OBSERVED" ]; then
  : > "$PS_OBSERVED"
  printf 'exit\n' > "$MEMBER_GATE"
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
			if err := tree.Close(); !errors.Is(err, context.DeadlineExceeded) {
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
