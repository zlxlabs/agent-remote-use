package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/node"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// File rows come from the upload endpoint; the following control call is a
// synchronization point proving that no rejected call preceded it on the wire.
func TestExecFileReferencesAuthorizedBeforeDispatch(t *testing.T) {
	h := startGateway(t)
	nodeToken := h.addDevice(t, "mac1")
	peer := dialFakeNode(t, h, "mac1", nodeToken, map[string]string{"exec": "exec"})
	caller := h.createAgentWithCaps(t, "exec", "mac1:exec")
	handle := leaseIDFrom(t, acquireBody(t, h, caller, map[string]any{"device": "mac1", "resource": "exec"}, http.StatusOK))
	good := putFileOK(t, h, caller, handle, "good.txt", []byte("good"))
	expired := putFileOK(t, h, caller, handle, "expired.txt", []byte("expired"))
	if _, err := h.g.db.Exec(`UPDATE files SET expire_at = ? WHERE id = ?`, h.g.clock.Now().Unix()-1, expired.FileID); err != nil {
		t.Fatal(err)
	}
	h.addDevice(t, "mac2")
	otherRaw := h.do(t, h.admin, "POST", "/v1/admin/tokens", map[string]string{"kind": proto.KindAgent, "user": "u2", "resources": "mac2:echo"}, http.StatusOK)
	var other struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(otherRaw, &other); err != nil {
		t.Fatal(err)
	}
	otherLease := h.insertLeaseForToken(t, other.Token, "mac2", "echo")
	foreign := putFileOK(t, h, other.Token, otherLease.ID+".handle-secret", "foreign.txt", []byte("foreign"))
	h.addDevice(t, "mac3")
	uploader := h.createAgent(t, "mac3:echo")
	uploaderLease := h.insertLeaseForToken(t, uploader, "mac3", "echo")
	restricted := putFileOK(t, h, uploader, uploaderLease.ID+".handle-secret", "restricted.txt", []byte("restricted"))

	post := func(id string, params map[string]any) (int, []byte) {
		t.Helper()
		payload, err := json.Marshal(map[string]any{"call_id": id, "lease_id": handle, "resource": "exec", "tool": "exec", "wait": false, "params": params})
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest(http.MethodPost, h.url+"/v1/calls", bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+caller)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, raw
	}
	cases := []struct {
		name, id, code string
		status         int
	}{
		{"foreign", foreign.FileID, proto.UNAUTHORIZED, http.StatusUnauthorized},
		{"restricted", restricted.FileID, proto.UNAUTHORIZED, http.StatusUnauthorized},
		{"expired", expired.FileID, proto.NOT_FOUND, http.StatusNotFound},
	}
	for i, tc := range cases {
		for _, field := range []string{"stdin", "argv", "ARGV"} {
			ref := proto.FileRefPrefix + tc.id
			params := map[string]any{"argv": []string{"tool", "ordinary"}}
			if field == "stdin" {
				params["stdin"] = ref
			} else {
				delete(params, "argv")
				params[field] = []string{"tool", "ordinary", ref}
			}
			id := fmt.Sprintf("c_denied_%d_%s", i, field)
			status, raw := post(id, params)
			if status != tc.status {
				t.Errorf("%s %s status=%d want=%d body=%s", tc.name, field, status, tc.status, raw)
			} else if code := errCode(t, raw); code != tc.code {
				t.Errorf("%s %s code=%s want=%s", tc.name, field, code, tc.code)
			}
		}
	}
	for i, argv := range [][]string{{"tool", "ordinary", proto.FileRefPrefix + good.FileID}, {"tool", "ordinary", "aru-file:"}} {
		id := fmt.Sprintf("c_allowed_%d", i)
		status, raw := post(id, map[string]any{"argv": argv})
		if status != http.StatusOK {
			t.Fatalf("allowed status=%d body=%s", status, raw)
		}
		msg := peer.readFrame(t, "allowed call")
		for msg.Type != "call" {
			msg = peer.readFrame(t, "allowed call")
		}
		if msg.CallID != id {
			t.Fatalf("unexpected frame before allowed call %s: type=%s call_id=%s", id, msg.Type, msg.CallID)
		}
		var params struct {
			Argv []string `json:"argv"`
		}
		if err := json.Unmarshal(msg.Params, &params); err != nil {
			t.Fatal(err)
		}
		if len(params.Argv) != len(argv) {
			t.Fatalf("argv=%q want=%q", params.Argv, argv)
		}
		for j := range argv {
			if params.Argv[j] != argv[j] {
				t.Fatalf("argv=%q want=%q", params.Argv, argv)
			}
		}
		peer.send(t, proto.WSMessage{Type: "call_result", DispatchID: msg.DispatchID, Status: proto.CallSucceeded, Result: json.RawMessage(`{"ok":true}`)})
		for {
			if ack := peer.readFrame(t, "result ack"); ack.Type == "call_result_ack" && ack.DispatchID == msg.DispatchID {
				break
			}
		}
	}

	// Exercise an actual node and process after checking the wire boundary.
	h2 := startGateway(t)
	nodeToken2 := h2.addDevice(t, "mac1")
	caller2 := h2.createAgentWithCaps(t, "exec", "mac1:exec")
	connected := make(chan struct{}, 1)
	n, err := node.New(node.Config{GatewayURL: h2.url, Token: nodeToken2, Device: "mac1", DataDir: t.TempDir(), AllowExec: true, Connected: connected})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = n.Run(ctx) }()
	select {
	case <-connected:
	case <-time.After(5 * time.Second):
		t.Fatal("node did not connect")
	}
	handle2 := leaseIDFrom(t, acquireBody(t, h2, caller2, map[string]any{"device": "mac1", "resource": "exec"}, http.StatusOK))
	upload := putFileOK(t, h2, caller2, handle2, "content.txt", []byte("authorized content"))
	raw := h2.do(t, caller2, "POST", "/v1/calls", map[string]any{"call_id": "c_real_exec", "lease_id": handle2, "resource": "exec", "tool": "exec", "params": map[string]any{"argv": []string{"cat", proto.FileRefPrefix + upload.FileID}}}, http.StatusOK)
	var result struct {
		Status string `json:"status"`
		Result struct {
			ExitCode int    `json:"exit_code"`
			Stdout   string `json:"stdout"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	if result.Status != proto.CallSucceeded || result.Result.ExitCode != 0 || result.Result.Stdout != "authorized content" {
		t.Fatalf("real exec result=%s", raw)
	}
	raw = h2.do(t, caller2, "POST", "/v1/calls", map[string]any{"call_id": "c_real_stdin", "lease_id": handle2, "resource": "exec", "tool": "exec", "params": map[string]any{"argv": []string{"cat"}, "stdin": proto.FileRefPrefix + upload.FileID}}, http.StatusOK)
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	if result.Status != proto.CallSucceeded || result.Result.ExitCode != 0 || result.Result.Stdout != "authorized content" {
		t.Fatalf("real stdin result=%s", raw)
	}

}
