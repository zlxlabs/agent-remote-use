package exec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	execdecl "github.com/zlxlabs/agent-remote-use/adapter/exec/decl"
	"github.com/zlxlabs/agent-remote-use/internal/proctree"
)

type linuxProcRecord struct {
	PID       int    `json:"pid"`
	StartTime string `json:"start_time"`
	BootID    string `json:"boot_id"`
}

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
			starter, err := proctree.NewStarter()
			must(t, err)
			must(t, starter.AfterStart(leader))
			t.Cleanup(starter.Release)
			var rec linuxProcRecord
			must(t, json.Unmarshal([]byte(starter.LeaseProcJSON()), &rec))
			must(t, leader.Process.Kill())
			// Observe the kernel's exit event without reaping the leader.
			var info unix.Siginfo
			must(t, unix.Waitid(unix.P_PID, rec.PID, &info, unix.WEXITED|unix.WNOWAIT, nil))
			if reap {
				_ = leader.Wait()
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			live, err := proctree.ProcessGroupHasLiveMembersContext(ctx, rec.PID)
			must(t, err)
			if !live {
				t.Fatal("member was not alive before recorded cleanup")
			}
			termErr := proctree.TerminateRecordedProcessGroup(ctx, rec.PID, rec.StartTime, rec.BootID)
			live, err = proctree.ProcessGroupHasLiveMembersContext(ctx, rec.PID)
			must(t, err)
			if (termErr != nil) != reap || live != reap {
				t.Fatalf("after recorded cleanup: group live=%t err=%v (leader reaped=%t)", live, termErr, reap)
			}
			if reap {
				must(t, member.Process.Kill())
				_ = member.Wait()
				must(t, proctree.TerminateRecordedProcessGroup(ctx, rec.PID, rec.StartTime, rec.BootID))
			}
		})
	}
}

// 设计验收：exec 启动的后台进程活到回收，回收后进程消失。后台子进程必须
// 在调用返回后仍然存活（leader 保留为僵尸以保住进程组号），并由租约回收
// 终止；删除回收时的终止逻辑或调用返回时的终止逻辑都会红。
func TestExecKeepsBackgroundGroupUntilLeaseCleanup(t *testing.T) {
	dir := t.TempDir()
	a := New(dir)
	out, err := a.Invoke("exec", testParams(dir, "sh", "-c", `sleep 120 >/dev/null 2>&1 & echo "$$ $!"`))
	if err != nil {
		t.Fatal(err)
	}
	var res execdecl.Result
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatal(err, string(out))
	}
	fields := strings.Fields(res.Stdout)
	if len(fields) != 2 {
		t.Fatalf("unexpected shell output %q", res.Stdout)
	}
	leader, err := strconv.Atoi(fields[0])
	if err != nil {
		t.Fatal(err)
	}
	child, err := strconv.Atoi(fields[1])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if processRunning(child) {
			_ = syscall.Kill(child, syscall.SIGKILL)
		}
	})
	if !processRunning(child) {
		t.Fatal("background child died with the call; it must survive until the lease ends")
	}
	if state := processState(t, leader); state != "Z" {
		t.Fatalf("leader state = %q, want the unreaped zombie that reserves the group number", state)
	}
	record := filepath.Join(dir, "leases", "L1", "procs", "d_1.json")
	b, err := os.ReadFile(record)
	if err != nil {
		t.Fatalf("read persisted process record of the live group: %v", err)
	}
	var rec linuxProcRecord
	if err := json.Unmarshal(b, &rec); err != nil {
		t.Fatalf("decode persisted process record: %v", err)
	}
	if rec.PID != leader || rec.StartTime == "" || rec.BootID == "" {
		t.Fatalf("persisted process identity: PID=%d StartTime=%q BootID=%q; want PID=%d and non-empty StartTime and BootID",
			rec.PID, rec.StartTime, rec.BootID, leader)
	}
	if err := a.CleanupSession("L1", "exec"); err != nil {
		t.Fatal(err)
	}
	if processRunning(child) {
		t.Fatal("background child survived the lease cleanup")
	}
	if _, err := os.Stat(record); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("process record after the cleanup: %v; want absent", err)
	}
}

// 退出状态必须在不回收 leader 的前提下取到：回收发生在租约结束，调用结果
// 不能等那时才有。改坏 siginfo 解码（偏移或状态码）会红。
func TestExecReportsExitStatusWithoutReaping(t *testing.T) {
	dir := t.TempDir()
	a := New(dir)
	invoke := func(dispatch, script string) execdecl.Result {
		t.Helper()
		params, err := json.Marshal(execdecl.Internal{
			Params:   execdecl.Params{Argv: []string{"sh", "-c", script}},
			LeaseDir: dir, LeaseID: "L1", DispatchID: dispatch,
		})
		if err != nil {
			t.Fatal(err)
		}
		out, err := a.Invoke("exec", params)
		if err != nil {
			t.Fatal(err)
		}
		var res execdecl.Result
		if err := json.Unmarshal(out, &res); err != nil {
			t.Fatal(err, string(out))
		}
		return res
	}
	// 后台成员让组保持非空：leader 必须留作僵尸（进程组号不被复用），
	// 退出状态仍要在调用返回时给出。
	res := invoke("d_exit", `sleep 120 >/dev/null 2>&1 & echo "$$ $!"; exit 7`)
	fields := strings.Fields(res.Stdout)
	if len(fields) != 2 {
		t.Fatalf("unexpected shell output %q", res.Stdout)
	}
	leader, err := strconv.Atoi(fields[0])
	if err != nil {
		t.Fatal(err)
	}
	child, err := strconv.Atoi(fields[1])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if processRunning(child) {
			_ = syscall.Kill(child, syscall.SIGKILL)
		}
	})
	if state := processState(t, leader); state != "Z" {
		t.Fatalf("leader state = %q, want the unreaped zombie that reserves the group number", state)
	}
	if res.ExitCode != 7 || res.Signal != "" {
		t.Fatalf("exit status = %+v, want exit code 7", res)
	}
	if res := invoke("d_signal", "kill -TERM $$"); res.ExitCode != -1 || res.Signal != "terminated" {
		t.Fatalf("signal status = %+v, want terminated", res)
	}
	if err := a.CleanupSession("L1", "exec"); err != nil {
		t.Fatal(err)
	}
	if processRunning(child) {
		t.Fatal("background child survived the lease cleanup")
	}
}

// processRunning 报告进程是否还能运行：僵尸不能运行，且可能被 init 收养后
// 迟迟不消失，不能用「pid 还在」判断存活。
func processRunning(pid int) bool {
	state, err := readTestProcessState(pid)
	return err == nil && state != "Z"
}

func processState(t *testing.T, pid int) string {
	t.Helper()
	state, err := readTestProcessState(pid)
	if err != nil {
		return fmt.Sprintf("gone (%v)", err)
	}
	return state
}

func readTestProcessState(pid int) (string, error) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return "", err
	}
	// State is the first field after the parenthesized command name.
	i := strings.LastIndexByte(string(b), ')')
	fields := strings.Fields(string(b[i+1:]))
	if i < 0 || len(fields) < 20 {
		return "", fmt.Errorf("invalid /proc/%d/stat", pid)
	}
	return fields[0], nil
}
