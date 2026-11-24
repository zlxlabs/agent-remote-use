package node

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/adapter/echo"
	"github.com/zlxlabs/agent-remote-use/adapter/exec"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestPrepareOutputPathIncludesDispatchID(t *testing.T) {
	fg := newFakeGateway(t)
	fg.setFile([]byte("x"), "app.bin")
	ad := &echo.Adapter{}
	n := newNodeForTest(t, fg.srv.URL, ad)
	grantLease(n, "L1")
	resp := n.handleCall(callMsg("c_iso", "L1", `{"path":"aru-file:f_test","out_path":""}`))
	if resp.Status != proto.CallSucceeded {
		t.Fatalf("status=%s error=%s", resp.Status, resp.Error)
	}
	var sent struct {
		OutPath string `json:"out_path"`
	}
	if err := json.Unmarshal(ad.LastParams, &sent); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join("leases", "L1", "out", "d_c_iso", "out_path")
	if !strings.Contains(sent.OutPath, want) {
		t.Fatalf("out path=%s want contain %s", sent.OutPath, want)
	}
}

func TestPrepareRejectsDispatchIDPathSeparators(t *testing.T) {
	n := newNodeForTest(t, "http://127.0.0.1:1", &echo.Adapter{})
	grantLease(n, "L1")
	env := &callEnv{
		CallID: "c", DispatchID: "a/b", LeaseID: "L1", Device: "mac1",
		Resource: "echo", Tool: "echo", Params: json.RawMessage(`{"out_path":""}`), n: n,
	}
	err := (prepareStage{}).run(env)
	if err == nil || !strings.Contains(err.Error(), "dispatch_id") {
		t.Fatalf("err=%v", err)
	}
}

func TestFinishUploadStaysInflightUntilComplete(t *testing.T) {
	fg := newFakeGateway(t)
	content := []byte("artifact-bytes")
	fg.setFile(content, "app.bin")
	hold := make(chan struct{})
	started := make(chan struct{})
	fg.artifactHold = hold
	fg.artifactStarted = started
	var release sync.Once
	unblock := func() { release.Do(func() { close(hold) }) }
	t.Cleanup(unblock)
	n := newNodeForTest(t, fg.srv.URL, &echo.Adapter{})
	n.cfg.DrainTimeout = 5 * time.Second
	grantLease(n, "L1")
	leaseDir := n.leaseDir("L1")
	callDone := make(chan proto.WSMessage, 1)
	go func() {
		callDone <- n.handleCall(callMsg("c_hold", "L1", `{"path":"aru-file:f_test","out_path":""}`))
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("upload did not start")
	}
	reclaimDone := make(chan proto.WSMessage, 1)
	go n.runReclaim(proto.WSMessage{
		Type: proto.WSReclaim, LeaseID: "L1", Device: "mac1",
		LeaseResources: []string{"echo"}, Reason: proto.ReclaimExpired, ReclaimID: "rcl_L1",
	}, func(msg proto.WSMessage) error {
		reclaimDone <- msg
		return nil
	})
	if _, err := os.Stat(leaseDir); err != nil {
		t.Fatalf("lease dir removed while upload blocked: %v", err)
	}
	n.opsMu.Lock()
	_, stillInflight := n.inflight["d_c_hold"]
	n.opsMu.Unlock()
	if !stillInflight {
		t.Fatal("finish upload was unregistered from inflight")
	}
	unblock()
	select {
	case resp := <-callDone:
		if resp.Status != proto.CallSucceeded {
			t.Fatalf("call status=%s error=%s", resp.Status, resp.Error)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("call did not return after upload unblocked")
	}
	select {
	case <-reclaimDone:
	case <-time.After(5 * time.Second):
		t.Fatal("reclaim did not finish after upload")
	}
	if _, err := os.Stat(leaseDir); !os.IsNotExist(err) {
		t.Fatalf("lease dir still present after reclaim: %v", err)
	}
}

func TestCallCancelAbortsBlockedArtifactUpload(t *testing.T) {
	fg := newFakeGateway(t)
	fg.setFile([]byte("artifact-bytes"), "app.bin")
	hold := make(chan struct{})
	started := make(chan struct{})
	fg.artifactHold = hold
	fg.artifactStarted = started
	var release sync.Once
	t.Cleanup(func() { release.Do(func() { close(hold) }) })
	n := newNodeForTest(t, fg.srv.URL, &echo.Adapter{})
	grantLease(n, "L1")
	callDone := make(chan proto.WSMessage, 1)
	go func() {
		callDone <- n.handleCall(callMsg("c_cancel_up", "L1", `{"path":"aru-file:f_test","out_path":""}`))
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("upload did not start")
	}
	n.cancelCallContext("d_c_cancel_up")
	select {
	case resp := <-callDone:
		if resp.Status != proto.PARTIAL {
			t.Fatalf("status=%s error=%s, want PARTIAL after canceled upload", resp.Status, resp.Error)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled upload did not abort")
	}
}

func TestExecBinaryResultRoundTripViaPipeline(t *testing.T) {
	fg := newFakeGateway(t)
	payload := []byte{0x00, 0xff, 0xfe, 0x80, 0x81}
	src := filepath.Join(t.TempDir(), "payload.bin")
	if err := os.WriteFile(src, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	n := newExecNodeForTest(t, true, fg.srv.URL, exec.New(t.TempDir()))
	grantExecLease(n, "L1", true)
	params, _ := json.Marshal(map[string]any{"argv": []string{"cat", src}})
	resp := n.handleCall(proto.WSMessage{
		CallID: "c_bin", DispatchID: "d_bin", LeaseID: "L1", Resource: "exec", Tool: "exec",
		Params: params,
	})
	if resp.Status != proto.CallSucceeded {
		t.Fatalf("status=%s error=%s result=%s", resp.Status, resp.Error, resp.Result)
	}
	var result struct {
		Stdout         string `json:"stdout"`
		StdoutEncoding string `json:"stdout_encoding"`
		StdoutFile     string `json:"stdout_file"`
		StdoutOverflow string `json:"stdout_overflow"`
	}
	if err := json.Unmarshal(resp.Result, &result); err != nil {
		t.Fatal(err, string(resp.Result))
	}
	if result.StdoutEncoding != "binary" || result.Stdout != "" || result.StdoutFile == "" || result.StdoutOverflow != "" {
		t.Fatalf("wire result=%+v raw=%s", result, resp.Result)
	}
	fg.mu.Lock()
	arts := append([]artifactReq(nil), fg.artifacts...)
	fg.mu.Unlock()
	if len(arts) != 1 || arts[0].name != "stdout_file" || string(arts[0].body) != string(payload) {
		t.Fatalf("uploaded=%+v want stdout_file bytes %q", arts, payload)
	}
	if result.StdoutFile != "f_art_1" {
		t.Fatalf("stdout_file=%q want uploaded id", result.StdoutFile)
	}
}
