//go:build linux

package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/sys/unix"

	execadapter "github.com/zlxlabs/agent-remote-use/adapter/exec"
	execdecl "github.com/zlxlabs/agent-remote-use/adapter/exec/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// 设计验收：exec 启动的后台进程活到回收，回收后进程消失。后台子进程在调用
// 返回后必须仍存活（leader 保留为僵尸，进程组号不被复用），整租约回收后
// 必须被终止且回收报 ok；短命命令与自行退出的子进程是同组对照。
func TestReclaimExecAfterLeaderExit(t *testing.T) {
	for _, tc := range []struct {
		name   string
		script string
	}{
		{"background child", `sleep 120 </dev/null >/dev/null 2>&1 & echo "done $$ $!"`},
		{"short command", `echo "done $$"`},
		{"child already exited", `true & child=$!; wait "$child" || exit; echo "done $$ $child"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, err := New(Config{GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1", DataDir: t.TempDir(), AllowExec: true})
			if err != nil {
				t.Fatal(err)
			}
			grantExecLease(n, "L1", false)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.CloseNow()
				_ = n.serve(ctx, conn, func(m proto.WSMessage) error {
					if m.Type == proto.WSCallResult || m.Type == proto.WSReclaimResult {
						return writeWS(conn, m)
					}
					return nil
				})
			}))
			defer srv.Close()
			conn, _, err := websocket.Dial(ctx, srv.URL, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.CloseNow()
			write := func(m proto.WSMessage) {
				t.Helper()
				if err := writeWS(conn, m); err != nil {
					t.Fatal(err)
				}
			}
			read := func() (m proto.WSMessage) {
				t.Helper()
				if err := readWS(ctx, conn, &m); err != nil {
					t.Fatal(err)
				}
				return m
			}
			callExec := func(dispatch, script string) execdecl.Result {
				t.Helper()
				params, err := json.Marshal(execdecl.Params{Argv: []string{"sh", "-c", script}})
				if err != nil {
					t.Fatal(err)
				}
				write(proto.WSMessage{Type: "call", LeaseID: "L1", CallID: "c_" + dispatch, DispatchID: dispatch, Resource: execResource, Tool: "exec", Params: params})
				call := read()
				var output execdecl.Result
				if call.Type != proto.WSCallResult || call.DispatchID != dispatch || call.Status != proto.CallSucceeded ||
					json.Unmarshal(call.Result, &output) != nil || output.ExitCode != 0 {
					t.Fatalf("exec result on wire: %+v", call)
				}
				return output
			}
			output := callExec("d_exec", tc.script)
			stdout := strings.Fields(output.Stdout)
			if len(stdout) < 2 || stdout[0] != "done" {
				t.Fatalf("unexpected shell output %q", output.Stdout)
			}
			pgid, err := strconv.Atoi(stdout[1])
			if err != nil || pgid <= 0 {
				t.Fatalf("invalid process group in %q", output.Stdout)
			}
			var child int
			if tc.name == "background child" {
				if len(stdout) != 3 {
					t.Fatalf("missing background pid in %q", output.Stdout)
				}
				child, err = strconv.Atoi(stdout[2])
				if err != nil || child <= 0 {
					t.Fatalf("invalid background pid in %q", output.Stdout)
				}
				// If the regression leaks the sleep, terminate that exact task at
				// test teardown. Never signal the numeric group from the fixture.
				fd, err := unix.PidfdOpen(child, 0)
				if err == nil {
					defer unix.Close(fd)
					if group, err := unix.Getpgid(child); err == nil && group == pgid {
						defer unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0)
					}
				} else if !errors.Is(err, unix.ESRCH) {
					t.Fatal(err)
				}
				// The background process must survive the call: the same lease
				// sees it alive in a later exec.
				if !processRunning(child) {
					t.Fatal("background child died with the call; it must live until the lease ends")
				}
				probe := callExec("d_probe", fmt.Sprintf("kill -0 %d && echo alive", child))
				if !strings.Contains(probe.Stdout, "alive") {
					t.Fatalf("background child not visible in the next exec of the same lease: %q", probe.Stdout)
				}
			}

			write(proto.WSMessage{Type: proto.WSReclaim, ReclaimID: "reclaim-exec", LeaseID: "L1", LeaseResources: []string{execResource}, Reason: proto.ReclaimRelease})
			got := read()
			if got.Type != proto.WSReclaimResult || got.ReclaimID != "reclaim-exec" || got.LeaseID != "L1" || got.Status != proto.ReclaimOK || got.Error != "" || len(got.FailedResources) != 0 ||
				len(got.ResourceVerdicts) != 1 || got.ResourceVerdicts[0].Resource != execResource || got.ResourceVerdicts[0].Clean != proto.CleanProven || !got.ResourceVerdicts[0].Ready {
				t.Errorf("reclaim_result on wire: %+v; want clean and ready", got)
			}
			if live, err := execadapter.ProcessGroupHasLiveMembers(pgid); err != nil || live {
				t.Errorf("process group %d after reclaim: live=%t err=%v", pgid, live, err)
			}
			if child != 0 && processRunning(child) {
				t.Errorf("background child %d survived the reclaim", child)
			}
			path := filepath.Join(n.leaseDir("L1"), "procs", "d_exec.json")
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("process record %s after reclaim: %v; want absent", path, err)
			}
		})
	}
}

// processRunning 报告进程是否还能运行：僵尸不能运行，且可能被 init 收养后
// 迟迟不消失，不能用「pid 还在」判断存活。
func processRunning(pid int) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return false
	}
	fields := strings.Fields(s[i+1:])
	return len(fields) > 0 && fields[0] != "Z"
}
