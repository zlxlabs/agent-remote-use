package client

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/gateway"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/node"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestFsPushResourceBindingRealGateway(t *testing.T) {
	for _, tc := range []struct {
		name        string
		resources   []string
		mcp, denied bool
	}{
		{"cli-multi", []string{"fs", "exec"}, false, false},
		{"mcp-multi", []string{"fs", "exec"}, true, false},
		{"cli-fs-only", []string{"fs"}, false, false},
		{"mcp-no-fs", []string{"exec"}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			admin, err := gateway.Init(dir)
			if err != nil {
				t.Fatal(err)
			}
			gw, err := gateway.Open(dir, lease.SystemClock{})
			if err != nil {
				t.Fatal(err)
			}
			var mu sync.Mutex
			var uploads []string
			calls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				if r.Method == "POST" && r.URL.Path == "/v1/files" {
					uploads = append(uploads, r.URL.Query().Get("resource"))
				}
				if r.Method == "POST" && r.URL.Path == "/v1/calls" {
					calls++
				}
				mu.Unlock()
				gw.Handler().ServeHTTP(w, r)
			}))
			t.Cleanup(func() { server.Close(); _ = gw.Close() })
			do := func(token, path string, body any) map[string]any {
				t.Helper()
				raw, e := json.Marshal(body)
				if e != nil {
					t.Fatal(e)
				}
				req, e := http.NewRequest("POST", server.URL+path, bytes.NewReader(raw))
				if e != nil {
					t.Fatal(e)
				}
				req.Header.Set("Authorization", "Bearer "+token)
				req.Header.Set("Content-Type", "application/json")
				resp, e := http.DefaultClient.Do(req)
				if e != nil {
					t.Fatal(e)
				}
				defer resp.Body.Close()
				data, e := io.ReadAll(resp.Body)
				if e != nil {
					t.Fatal(e)
				}
				if resp.StatusCode != 200 {
					t.Fatalf("%s status=%d: %s", path, resp.StatusCode, data)
				}
				var out map[string]any
				if e := json.Unmarshal(data, &out); e != nil {
					t.Fatal(e)
				}
				return out
			}
			agent := do(admin, "/v1/admin/tokens", map[string]string{"kind": "agent", "user": "u1", "resources": "device:fs,device:exec", "capabilities": "fs,exec"})["token"].(string)
			nodeToken := do(admin, "/v1/admin/devices", map[string]string{"name": "device"})["token"].(string)
			connected := make(chan struct{}, 1)
			n, err := node.New(node.Config{GatewayURL: server.URL, Token: nodeToken, Device: "device", DataDir: t.TempDir(), AllowFS: true, AllowExec: true, Connected: connected})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { defer close(done); _ = n.Run(ctx) }()
			t.Cleanup(func() { cancel(); <-done })
			select {
			case <-connected:
			case <-time.After(10 * time.Second):
				t.Fatal("node connection timeout")
			}
			id, secret, err := proto.NewLeaseHandle()
			if err != nil {
				t.Fatal(err)
			}
			do(agent, "/v1/leases", map[string]any{"lease_id": id, "holder_key_hash": proto.HashLeaseSecret(secret), "holder": "test", "device": "device", "resources": tc.resources})
			handle := id + "." + secret
			source := filepath.Join(t.TempDir(), "source")
			dest := filepath.Join(t.TempDir(), "dest")
			if err := os.WriteFile(source, []byte("payload"), 0600); err != nil {
				t.Fatal(err)
			}
			var output bytes.Buffer
			env := &Env{Gateway: server.URL, Token: agent, Stdout: &output}
			var fileID string
			if tc.mcp {
				raw, _ := json.Marshal(map[string]any{"name": "fs_push", "arguments": map[string]string{"path": source, "dest": dest, "lease": handle}})
				result, rpcErr := callTool(env, raw, &mcpLeaseMemory{})
				if rpcErr != nil {
					t.Fatalf("rpc: %+v", rpcErr)
				}
				if tc.denied {
					if !result.IsError {
						t.Fatalf("expected rejection: %+v", result)
					}
				} else {
					if result.IsError {
						t.Fatalf("push: %+v", result)
					}
					var out map[string]any
					if err := json.Unmarshal([]byte(result.Content[0].Text), &out); err != nil {
						t.Fatal(err)
					}
					fileID, _ = out["file_id"].(string)
				}
			} else {
				err := mustOp(t, "fs.push").Run(env, map[string]string{"path": source, "dest": dest, "lease": handle})
				if err != nil {
					t.Fatalf("push: %v", err)
				}
				var out map[string]any
				if err := json.Unmarshal(output.Bytes(), &out); err != nil {
					t.Fatal(err)
				}
				fileID, _ = out["file_id"].(string)
			}
			mu.Lock()
			gotUploads := append([]string(nil), uploads...)
			gotCalls := calls
			mu.Unlock()
			if len(gotUploads) != 1 || gotUploads[0] != "fs" {
				t.Fatalf("upload resources=%v", gotUploads)
			}
			if tc.denied {
				if gotCalls != 0 {
					t.Fatalf("calls=%d", gotCalls)
				}
				return
			}
			if gotCalls != 1 {
				t.Fatalf("calls=%d", gotCalls)
			}
			got, err := os.ReadFile(dest)
			if err != nil || string(got) != "payload" {
				t.Fatalf("dest=%q err=%v", got, err)
			}
			db, err := sql.Open("sqlite", filepath.Join(dir, "aru.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			var resource string
			if err := db.QueryRow("SELECT resource FROM files WHERE id = ?", fileID).Scan(&resource); err != nil || resource != "fs" {
				t.Fatalf("file resource=%q err=%v", resource, err)
			}
		})
	}
}

func TestFsSyncNonterminalKeepsCallID(t *testing.T) {
	for _, status := range []string{proto.RESULT_UNKNOWN, proto.CallRunning} {
		for _, tool := range []string{"pull", "push"} {
			t.Run(status+"/"+tool, func(t *testing.T) {
				g := newFsTestGateway(t, "")
				g.callStatus = status
				if status == proto.RESULT_UNKNOWN {
					g.callError = proto.RESULT_UNKNOWN
				}
				source := filepath.Join(t.TempDir(), "source")
				if err := os.WriteFile(source, []byte("x"), 0600); err != nil {
					t.Fatal(err)
				}
				err := mustOp(t, "fs."+tool).Run(&Env{Gateway: g.srv.URL, Token: "agent", Stdout: io.Discard}, map[string]string{"lease": "L.1", "path": source, "out": filepath.Join(t.TempDir(), "out"), "dest": "/destination"})
				calls := g.calls()
				if len(calls) != 1 {
					t.Fatalf("calls=%v", calls)
				}
				id, _ := calls[0]["call_id"].(string)
				if id == "" || err == nil || !strings.Contains(err.Error(), id) || !strings.Contains(err.Error(), proto.RESULT_UNKNOWN) || !strings.Contains(err.Error(), "aru call result --id "+id) || strings.Contains(err.Error(), "INTERNAL") {
					t.Fatalf("id=%s err=%v", id, err)
				}
			})
		}
	}
}
