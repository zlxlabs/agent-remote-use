//go:build linux

package node

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	execadapter "github.com/zlxlabs/agent-remote-use/adapter/exec"
	"github.com/zlxlabs/agent-remote-use/proto"
	"golang.org/x/sys/unix"
)

func killProcessGroup(pid int) error { return execadapter.TerminateProcessGroup(pid) }

// setPgidAttr 启动独立进程组（与 exec 适配器使用同一个进程组约定）。
func setPgidAttr(cmd *exec.Cmd) *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}

// 只用真实 exec 写的记录驱动重启后的回收。即使首条出错，也必须终止后面的组。
func TestReclaimAllExecProcessGroupsAfterRestart(t *testing.T) {
	for _, mode := range []string{"all records valid", "first PID reused", "first boot ID invalid", "unfinished start intent"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			cfg := Config{GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1", DataDir: dir, AllowExec: true}
			producer, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			grantExecLease(producer, "L1", false)
			procs := filepath.Join(producer.leaseDir("L1"), "procs")
			watch := watchProcRecords(t, procs)
			dispatches := []string{"d_first", "d_second"}
			results := make([]chan proto.WSMessage, len(dispatches))
			for i, dispatch := range dispatches {
				result := make(chan proto.WSMessage, 1)
				results[i] = result
				t.Cleanup(func() { producer.handleCallCancel(proto.WSMessage{DispatchID: dispatch}) })
				go func() {
					result <- producer.handleCall(proto.WSMessage{
						CallID: dispatch, DispatchID: dispatch, LeaseID: "L1", Resource: "exec", Tool: "exec",
						Params: json.RawMessage(`{"argv":["sleep","60"],"timeout_seconds":15}`),
					})
				}()
			}
			cfg.DataDir = t.TempDir()
			restarted, err := New(cfg) // 没有租约、inflight 或 producer 的适配器句柄。
			if err != nil {
				t.Fatal(err)
			}
			dst := filepath.Join(restarted.leaseDir("L1"), "procs")
			if err := os.MkdirAll(dst, 0o700); err != nil {
				t.Fatal(err)
			}
			pids := make([]int, len(dispatches))
			for i, dispatch := range dispatches {
				b := readPublishedProc(t, watch, filepath.Join(procs, dispatch+".json"))
				var p leaseProc
				if err := json.Unmarshal(b, &p); err != nil {
					t.Fatal(err)
				}
				pids[i] = p.PID
				start, running, ok := procStartTime(p.PID)
				pgid, pgErr := unix.Getpgid(p.PID)
				if !ok || !running || pgErr != nil || pgid != p.PID || start != p.StartTime || p.BootID == "" {
					t.Fatalf("actual producer bytes %q do not identify the live group: running=%t pgid=%d err=%v", b, running, pgid, pgErr)
				}
				if i == 0 && (mode == "first PID reused" || mode == "first boot ID invalid") {
					if mode == "first PID reused" {
						p.StartTime = "0"
					} else {
						p.BootID = "invalid"
					}
					b, err = json.Marshal(p)
					if err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(dst, dispatch+".json"), b, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if pids[0] == pids[1] {
				t.Fatalf("fixture did not create two different groups: %v", pids)
			}
			if err := os.RemoveAll(procs); err != nil {
				t.Fatal(err)
			}
			if mode == "unfinished start intent" {
				if err := os.WriteFile(filepath.Join(dst, "d_pending.json"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var got proto.WSMessage
			restarted.runReclaim(proto.WSMessage{LeaseID: "L1", LeaseResources: []string{"exec"}}, func(res proto.WSMessage) error {
				got = res
				return nil
			})
			_, statErr := os.Stat(dst)
			if mode == "all records valid" {
				if got.Status != proto.ReclaimOK || !os.IsNotExist(statErr) {
					t.Errorf("reclaim = %s %s; directory stat = %v", got.Status, got.Error, statErr)
				}
			} else if got.Status != proto.ReclaimQuarantine || statErr != nil ||
				len(got.ResourceVerdicts) != 1 || got.ResourceVerdicts[0].FailedStep != proto.ReclaimStepProcs {
				t.Errorf("reclaim must quarantine at the process step and retain evidence: %+v; stat=%v", got, statErr)
			}
			for i, pid := range pids {
				wantLive := i == 0 && (mode == "first PID reused" || mode == "first boot ID invalid")
				live, err := execadapter.ProcessGroupHasLiveMembers(pid)
				if err != nil || live != wantLive {
					t.Errorf("group %d live=%t err=%v; want live=%t", pid, live, err, wantLive)
				}
				if wantLive {
					if err := unix.Kill(-pid, unix.SIGKILL); err != nil {
						t.Fatalf("clean up group left deliberately alive: %v", err)
					}
				}
				if call := awaitGate(t, results[i], "real exec to return"); call.Status != proto.CallSucceeded || !strings.Contains(string(call.Result), `"signal":"killed"`) {
					t.Errorf("exec result does not report SIGKILL: status=%s error=%s result=%s", call.Status, call.Error, call.Result)
				}
			}
		})
	}
}

func watchProcRecords(t *testing.T, dir string) *os.File {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		t.Fatal(err)
	}
	f := os.NewFile(uintptr(fd), "exec record watch")
	t.Cleanup(func() { _ = f.Close() })
	if _, err := unix.InotifyAddWatch(fd, dir, unix.IN_MOVED_TO); err != nil {
		t.Fatal(err)
	}
	if err := f.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return f
}

func readPublishedProc(t *testing.T, watch *os.File, path string) []byte {
	t.Helper()
	var events [4096]byte
	for {
		b, err := os.ReadFile(path)
		if err == nil && len(b) > 0 {
			return b
		}
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if _, err := watch.Read(events[:]); err != nil {
			t.Fatalf("waiting for actual producer to publish %s: %v", path, err)
		}
	}
}

// procStartTime 返回 PID 的进程启动时间（/proc/<pid>/stat 第 22 字段）。
// running=false 表示 PID 不存在（进程已退出）；ok=false 表示无法确认归属。
func procStartTime(pid int) (start string, running, ok bool) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, true
		}
		return "", false, false
	}
	s := string(b)
	// comm 可含空格与括号，从最后一个右括号之后取字段；
	// 其后第一个字段是 state（第 3 字段），starttime 是第 22 字段，即偏移 19。
	i := strings.LastIndex(s, ")")
	if i < 0 || i+2 > len(s) {
		return "", false, false
	}
	fields := strings.Fields(s[i+2:])
	if len(fields) < 20 {
		return "", false, false
	}
	return fields[19], true, true
}
