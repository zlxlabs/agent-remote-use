package exec

import (
	"context"
	"encoding/json"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestRecordedExecGroupWithUnreapedLeader(t *testing.T) {
	for _, reap := range []bool{false, true} {
		name := "unreaped leader authorizes member termination"
		if reap {
			name = "reaped leader cannot authorize a live group"
		}
		t.Run(name, func(t *testing.T) {
			start := func(pgid int) *exec.Cmd {
				t.Helper()
				cmd := exec.Command("sleep", "60")
				cmd.Dir = t.TempDir()
				cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: pgid}
				must(t, cmd.Start())
				t.Cleanup(func() {
					if cmd.ProcessState == nil {
						_ = cmd.Process.Kill()
						_ = cmd.Wait()
					}
				})
				return cmd
			}
			leader := start(0)
			member := start(leader.Process.Pid)
			starter, err := newProcStarter()
			must(t, err)
			must(t, starter.afterStart(leader))
			t.Cleanup(starter.release)
			var rec leaseProc
			must(t, json.Unmarshal([]byte(starter.leaseProcJSON()), &rec))
			must(t, leader.Process.Kill())
			// Observe the kernel's exit event without reaping the leader.
			var info unix.Siginfo
			must(t, unix.Waitid(unix.P_PID, rec.PID, &info, unix.WEXITED|unix.WNOWAIT, nil))
			if reap {
				_ = leader.Wait()
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			live, err := processGroupHasLiveMembers(ctx, rec.PID)
			must(t, err)
			if !live {
				t.Fatal("member was not alive before recorded cleanup")
			}
			termErr := TerminateRecordedProcessGroup(ctx, rec.PID, rec.StartTime, rec.BootID)
			live, err = processGroupHasLiveMembers(ctx, rec.PID)
			must(t, err)
			if (termErr != nil) != reap || live != reap {
				t.Fatalf("after recorded cleanup: group live=%t err=%v (leader reaped=%t)", live, termErr, reap)
			}
			if reap {
				must(t, member.Process.Kill())
				_ = member.Wait()
				must(t, TerminateRecordedProcessGroup(ctx, rec.PID, rec.StartTime, rec.BootID))
			}
		})
	}
}
