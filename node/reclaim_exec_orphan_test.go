//go:build linux

package node

import (
	"context"
	"encoding/json"
	"errors"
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

func TestReclaimExecAfterLeaderExit(t *testing.T) {
	for _, tc := range []struct {
		name   string
		script string
	}{
		{"background child", `sleep 120 & echo "done $$ $!"`},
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
			params, err := json.Marshal(execdecl.Params{Argv: []string{"sh", "-c", tc.script}})
			if err != nil {
				t.Fatal(err)
			}
			write(proto.WSMessage{Type: "call", LeaseID: "L1", CallID: "c_exec", DispatchID: "d_exec", Resource: execResource, Tool: "exec", Params: params})
			call := read()
			var output execdecl.Result
			if call.Type != proto.WSCallResult || call.DispatchID != "d_exec" || call.Status != proto.CallSucceeded ||
				json.Unmarshal(call.Result, &output) != nil || output.ExitCode != 0 {
				t.Fatalf("exec result on wire: %+v", call)
			}
			stdout := strings.Fields(output.Stdout)
			if len(stdout) < 2 || stdout[0] != "done" {
				t.Fatalf("unexpected shell output %q", output.Stdout)
			}
			pgid, err := strconv.Atoi(stdout[1])
			if err != nil || pgid <= 0 {
				t.Fatalf("invalid process group in %q", output.Stdout)
			}
			// If the regression leaks the sleep, terminate that exact task at
			// test teardown. Never signal the numeric group from the fixture.
			if tc.name == "background child" {
				if len(stdout) != 3 {
					t.Fatalf("missing background pid in %q", output.Stdout)
				}
				pid, err := strconv.Atoi(stdout[2])
				if err != nil || pid <= 0 {
					t.Fatalf("invalid background pid in %q", output.Stdout)
				}
				fd, err := unix.PidfdOpen(pid, 0)
				if err == nil {
					defer unix.Close(fd)
					if group, err := unix.Getpgid(pid); err == nil && group == pgid {
						defer unix.PidfdSendSignal(fd, unix.SIGKILL, nil, 0)
					}
				} else if !errors.Is(err, unix.ESRCH) {
					t.Fatal(err)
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
			path := filepath.Join(n.leaseDir("L1"), "procs", "d_exec.json")
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("process record %s after reclaim: %v; want absent", path, err)
			}
		})
	}
}
