package node

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/adapter/echo"
	"github.com/zlxlabs/agent-remote-use/adapter/fs"
	fsdecl "github.com/zlxlabs/agent-remote-use/adapter/fs/decl"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

type pausedFSPush struct {
	fsResource
	beforeCommit bool
	paused       chan struct{}
	resume       chan struct{}
}

func (p *pausedFSPush) pause() {
	close(p.paused)
	<-p.resume
}

// Keep the ordinary invocation path available for the pre-fix regression.
func (p *pausedFSPush) Invoke(tool string, raw []byte) ([]byte, error) {
	if p.beforeCommit {
		p.pause()
	}
	result, err := p.Adapter.Invoke(tool, raw)
	if !p.beforeCommit {
		p.pause()
	}
	return result, err
}

func (p *pausedFSPush) InvokeContext(ctx context.Context, tool string, raw []byte, claim func() error) ([]byte, error) {
	if p.beforeCommit {
		return p.Adapter.InvokeContext(ctx, tool, raw, func() error {
			p.pause()
			return claim()
		})
	}
	result, err := p.Adapter.InvokeContext(ctx, tool, raw, claim)
	p.pause()
	return result, err
}

func TestFSPushCancelAtPublication(t *testing.T) {
	for _, tc := range []struct {
		name         string
		replace      bool
		beforeCommit bool
	}{
		{"exclusive before commit", false, true},
		{"replace before commit", true, true},
		{"exclusive after commit", false, false},
		{"replace after commit", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const oldBytes = "original file"
			const newBytes = "downloaded bytes"
			fg := newFakeGateway(t)
			fg.setFile([]byte(newBytes), "payload.txt")
			root := t.TempDir()
			// TMPDIR 经符号链接（如 macOS 的 /var -> /private/var）时，适配器返回的是
			// 规范化路径；目标路径先从源头规范化，两侧才能直接比较。
			resolved, err := filepath.EvalSymlinks(root)
			if err != nil {
				t.Fatal(err)
			}
			root = resolved
			target := filepath.Join(root, "target.txt")
			params := fsdecl.PushParams{Path: target, Source: "aru-file:f_x"}
			if tc.replace {
				if err := os.WriteFile(target, []byte(oldBytes), 0o600); err != nil {
					t.Fatal(err)
				}
				params.IfExists = "replace"
				params.ExpectedVersion = fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(oldBytes)))
			}
			raw, err := json.Marshal(params)
			if err != nil {
				t.Fatal(err)
			}
			ad := &pausedFSPush{fsResource: fsResource{Adapter: &fs.Adapter{}}, beforeCommit: tc.beforeCommit,
				paused: make(chan struct{}), resume: make(chan struct{})}
			n, err := New(Config{GatewayURL: fg.srv.URL, Token: "t", Device: "mac1", DataDir: t.TempDir(),
				AllowFS: true, FSRoots: []string{root}, Adapters: map[string]Invoker{lease.ResourceFS: ad, "echo": &echo.Adapter{}}})
			if err != nil {
				t.Fatal(err)
			}
			grantFSLease(n, "L1", lease.ResourceFS, "echo")
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := websocket.Accept(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.CloseNow()
				_ = n.serve(ctx, conn, func(msg proto.WSMessage) error {
					if msg.Type == proto.WSCallResult {
						return writeWS(conn, msg)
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
			resume := sync.OnceFunc(func() { close(ad.resume) })
			defer resume()
			write := func(msg proto.WSMessage) {
				t.Helper()
				if err := writeWS(conn, msg); err != nil {
					t.Fatal(err)
				}
			}
			read := func() (msg proto.WSMessage) {
				t.Helper()
				if err := readWS(ctx, conn, &msg); err != nil {
					t.Fatal(err)
				}
				return msg
			}
			checkTarget := func(want string) {
				t.Helper()
				got, err := os.ReadFile(target)
				if want == "" && os.IsNotExist(err) {
					return
				}
				if want == "" || err != nil || string(got) != want {
					t.Fatalf("target got %q, %v; want %q (empty means absent)", got, err, want)
				}
			}
			call := proto.WSMessage{Type: "call", CallID: "push", DispatchID: "d_push", LeaseID: "L1",
				Resource: lease.ResourceFS, Tool: "push", Params: raw}
			write(call)
			awaitGate(t, ad.paused, "fs push publication boundary")
			wantStatus, wantBytes := proto.CallSucceeded, newBytes
			if tc.beforeCommit {
				wantStatus, wantBytes = proto.CallFailed, ""
				if tc.replace {
					wantBytes = oldBytes
				}
			}
			checkTarget(wantBytes)
			write(proto.WSMessage{Type: proto.WSCallCancel, CallID: call.CallID, DispatchID: call.DispatchID, LeaseID: call.LeaseID})
			// A result from the next frame proves the node processed call_cancel.
			probe := callMsg("probe", "L1", `{}`)
			probe.Type = "call"
			write(probe)
			if got := read(); got.DispatchID != probe.DispatchID || got.Status != proto.CallSucceeded {
				t.Fatalf("cancel fence result: %+v", got)
			}
			resume()
			got := read()
			if got.Type != proto.WSCallResult || got.CallID != call.CallID || got.DispatchID != call.DispatchID || got.Status != wantStatus {
				t.Errorf("push result: %+v; want %s", got, wantStatus)
			}
			if tc.beforeCommit {
				if !errorCodeMatches(got.Error, "CANCELED") || len(got.Result) != 0 {
					t.Errorf("canceled push returned error=%q result=%s", got.Error, got.Result)
				}
			} else {
				var result fsdecl.PushResult
				wantHash := fmt.Sprintf("%x", sha256.Sum256([]byte(newBytes)))
				if err := json.Unmarshal(got.Result, &result); err != nil || got.Error != "" || result.Path != target ||
					result.Size != int64(len(newBytes)) || result.SHA256 != wantHash || result.Version != "sha256:"+wantHash {
					t.Errorf("published push returned error=%q result=%s (decode: %v)", got.Error, got.Result, err)
				}
			}
			checkTarget(wantBytes)
			entries, err := os.ReadDir(root)
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				if entry.Name() != filepath.Base(target) {
					t.Errorf("push leaked temporary file %q", entry.Name())
				}
			}
		})
	}
}
