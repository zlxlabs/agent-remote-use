package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	execdecl "github.com/zlxlabs/agent-remote-use/adapter/exec/decl"
	"github.com/zlxlabs/agent-remote-use/node"
	"github.com/zlxlabs/agent-remote-use/proto"
)

type uploadPause struct {
	io.ReadCloser
	beforeRead func()
}

func (p uploadPause) Read(b []byte) (int, error) {
	p.beforeRead()
	return p.ReadCloser.Read(b)
}

func TestNodeUploadsAcrossLeaseRelease(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	agent := h.createAgentWithCaps(t, "exec", "mac1:exec")
	firstUpload, resume := make(chan string, 1), make(chan struct{})
	var pause, unpause sync.Once
	resultUpload := make(chan string, 1)
	handler := h.g.Handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/node/files" && r.URL.Query().Get("name") != "stale.bin" {
			r.Body = uploadPause{r.Body, func() {
				pause.Do(func() {
					firstUpload <- r.URL.Query().Get("dispatch_id")
					<-resume
				})
			}}
		}
		if r.URL.Path == "/v1/node/results" && r.URL.Query().Get("dispatch_id") != "d_stale" {
			resultUpload <- r.URL.Query().Get("dispatch_id")
		}
		handler.ServeHTTP(w, r)
	}))
	defer srv.Close()
	defer unpause.Do(func() { close(resume) })
	connected := make(chan struct{}, 1)
	n, err := node.New(node.Config{GatewayURL: srv.URL, Token: nodeTok, Device: "mac1",
		DataDir: t.TempDir(), AllowExec: true, Connected: connected})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { _ = n.Run(ctx) }()
	select {
	case <-connected:
	case <-time.After(5 * time.Second):
		t.Fatal("node did not connect")
	}
	request := map[string]any{"holder": "test", "device": "mac1", "resource": "exec"}
	handle := leaseIDFrom(t, acquireBody(t, h, agent, request, http.StatusOK))
	old := leaseRawID(handle)
	const callID = "c_upload_window"
	var running callResponse
	raw := h.do(t, agent, http.MethodPost, "/v1/calls", map[string]any{
		"call_id": callID, "lease_id": handle, "resource": "exec", "tool": "exec", "wait": false,
		"params": map[string]any{"argv": []string{"awk", `BEGIN { for (i=0; i<110000; i++) printf "0123456789" }`}},
	}, http.StatusOK)
	if err := json.Unmarshal(raw, &running); err != nil || running.Status != proto.CallRunning {
		t.Fatalf("async dispatch: %s (%v)", raw, err)
	}
	row := loadCallByID(t, h.g, callID)
	select {
	case got := <-firstUpload:
		if row == nil || got == "" || got != row.DispatchID {
			t.Fatalf("artifact request dispatch=%q call=%+v", got, row)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("exec did not reach artifact upload")
	}
	h.do(t, agent, http.MethodPost, "/v1/leases/release", map[string]string{"lease_id": handle}, http.StatusOK)
	assertOccupancy(t, h.g.db, old, "exec", false, true)
	unpause.Do(func() { close(resume) })
	waitFor(t, "exec terminal result", func() bool {
		row = loadCallByID(t, h.g, callID)
		return row != nil && row.Status != proto.CallRunning
	})
	if row.Status != proto.CallSucceeded {
		t.Fatalf("exec status=%s err=%q; want SUCCEEDED", row.Status, row.Err.String)
	}
	var ref struct {
		FileID string `json:"result_file"`
	}
	if err := json.Unmarshal([]byte(row.Result.String), &ref); err != nil || ref.FileID == "" {
		t.Fatalf("stored result reference=%q err=%v", row.Result.String, err)
	}
	result, err := h.g.getFile(ref.FileID)
	if err != nil || result.CallID != callID || result.LeaseID != old || result.Size <= proto.ResultFileThreshold {
		t.Fatalf("stored result file=%+v err=%v", result, err)
	}
	f, err := h.g.openFileContent(ref.FileID)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var execResult execdecl.Result
	if err := json.NewDecoder(f).Decode(&execResult); err != nil || execResult.ExitCode != 0 || execResult.StdoutFile == "" {
		t.Fatalf("exec artifact reference=%q exit=%d err=%v", execResult.StdoutFile, execResult.ExitCode, err)
	}
	artifact, err := h.g.getFile(execResult.StdoutFile)
	if err != nil || artifact.LeaseID != old || artifact.Kind != "output" || artifact.Size != 1100000 {
		t.Fatalf("stored artifact=%+v err=%v", artifact, err)
	}
	body, err := h.g.openFileContent(artifact.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	if got, err := io.ReadAll(body); err != nil || !bytes.Equal(got, bytes.Repeat([]byte("0123456789"), 110000)) {
		t.Fatalf("stored stdout bytes=%d err=%v", len(got), err)
	}

	waitResourceClean(t, h, "mac1", "exec")
	assertOccupancy(t, h.g.db, old, "exec", false, false)
	// 不用已终态的 call 测占用边界，否则错误地省略占用检查也会通过。
	seedUploadCall(t, h, old, "exec", "c_stale", "d_stale")
	assertRejected := func() {
		t.Helper()
		for _, path := range []string{"/v1/node/files?dispatch_id=d_stale&name=stale.bin", "/v1/node/results?dispatch_id=d_stale"} {
			_, raw := h.doRaw(t, nodeTok, http.MethodPost, path, []byte("stale"), http.StatusConflict)
			if errCode(t, raw) != proto.LEASE_EXPIRED {
				t.Fatalf("upload rejection = %s", raw)
			}
		}
	}
	assertRejected()
	// 复用 request 会撞已注入的 lease_id（#494），第二次申请用新 body。
	newHandle := leaseIDFrom(t, acquireBody(t, h, agent, map[string]any{"holder": "test", "device": "mac1", "resource": "exec"}, http.StatusOK))
	assertOccupancy(t, h.g.db, leaseRawID(newHandle), "exec", true, true)
	assertRejected()
	select {
	case got := <-resultUpload:
		if got != row.DispatchID {
			t.Fatalf("result request dispatch=%q want=%q", got, row.DispatchID)
		}
	default:
		t.Fatal("node did not produce a large result upload")
	}
}

func TestNodeUploadRevalidatesAtInsert(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"/v1/node/files?dispatch_id=d_call&name=out.bin", "/v1/node/results?dispatch_id=d_call"} {
		for _, transition := range []string{"finished reclaim", "terminal call", "result unknown"} {
			t.Run(path+"/"+transition, func(t *testing.T) {
				h := startGateway(t)
				nodeTok := h.addDevice(t, "mac1")
				agent := h.createAgent(t, "mac1:echo")
				l := h.insertLeaseForToken(t, agent, "mac1", "echo")
				seedUploadCall(t, h, l.ID, "echo", "c_call", "d_call")
				req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("payload"))
				req.Header.Set("Authorization", "Bearer "+nodeTok)
				var moved bool
				req.Body = uploadPause{req.Body, func() {
					if moved {
						return
					}
					moved = true // 准入已通过，尚未执行同锁入库。
					if transition == "finished reclaim" {
						h.g.mu.Lock()
						defer h.g.mu.Unlock()
						now := h.g.clock.Now()
						if _, err := h.g.relinquishResource(now, l, "echo", proto.ReclaimRelease); err != nil {
							t.Fatal(err)
						}
						if err := finishResourceOccupancy(h.g.db, l.ID, l.Device, "echo", now.Unix()); err != nil {
							t.Fatal(err)
						}
						return
					}
					if transition == "result unknown" {
						resp, err := h.g.markCallUnknown(l.HolderTokenID, "c_call")
						if err != nil || resp.Status != proto.CallUnknown {
							t.Fatalf("mark call unknown resp=%+v err=%v", resp, err)
						}
					} else if _, updated, err := h.g.persistCallResult(l.Device, proto.WSMessage{
						DispatchID: "d_call", Status: proto.CallSucceeded,
					}); err != nil || !updated {
						t.Fatalf("persist call result updated=%v err=%v", updated, err)
					}
				}}
				rec := httptest.NewRecorder()
				h.g.Handler().ServeHTTP(rec, req)
				if !moved {
					t.Fatalf("upload did not reach body: %d %s", rec.Code, rec.Body)
				}
				if transition == "result unknown" {
					if rec.Code != http.StatusOK {
						t.Fatalf("nonterminal upload: %d %s", rec.Code, rec.Body)
					}
					return
				}
				if rec.Code != http.StatusConflict || errCode(t, rec.Body.Bytes()) != proto.LEASE_EXPIRED {
					t.Fatalf("upload rejection: %d %s", rec.Code, rec.Body)
				}
				rows, err := h.g.listFilesByLease(l.ID)
				used, diskErr := h.g.storageUsed()
				if err != nil || diskErr != nil || len(rows) != 0 || used != 0 {
					t.Fatalf("rejected upload leaked: files=%d bytes=%d err=%v diskErr=%v", len(rows), used, err, diskErr)
				}
			})
		}
	}
}
