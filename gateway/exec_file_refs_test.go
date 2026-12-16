package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/node"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// File rows come from the upload endpoint; the following control call is a
// synchronization point proving that no rejected call preceded it on the wire.
func TestExecFileReferencesAuthorizedBeforeDispatch(t *testing.T) {
	if os.Getenv("ARU_EXEC_FILE_TEST_CHILD") == "1" {
		var input io.Reader = os.Stdin
		if len(os.Args) > 2 {
			file, err := os.Open(os.Args[len(os.Args)-1])
			if err != nil {
				os.Exit(2)
			}
			defer file.Close()
			input = file
		}
		if _, err := io.Copy(os.Stdout, input); err != nil {
			os.Exit(2)
		}
		os.Exit(0)
	}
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

	post := func(id string, params any) (int, []byte) {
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
		for _, field := range []string{"stdin", "argv"} {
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
	refGood, _ := json.Marshal(proto.FileRefPrefix + good.FileID)
	refForeign, _ := json.Marshal(proto.FileRefPrefix + foreign.FileID)
	ambiguous := []struct{ name, params, correct string }{
		{"duplicate_good_first", fmt.Sprintf(`{"argv":["tool",%s],"argv":["tool",%s]}`, refGood, refForeign), ""},
		{"duplicate_bad_first", fmt.Sprintf(`{"argv":["tool",%s],"argv":["tool",%s]}`, refForeign, refGood), ""},
		{"case_duplicate", fmt.Sprintf(`{"argv":["tool",%s],"ARGV":["tool",%s]}`, refGood, refForeign), "argv"},
		{"uppercase_argv", fmt.Sprintf(`{"ARGV":["tool",%s]}`, refForeign), "argv"},
		{"uppercase_stdin", fmt.Sprintf(`{"argv":["tool"],"STDIN":%s}`, refForeign), "stdin"},
		{"uppercase_output", `{"argv":["tool"],"STDOUT_FILE":"private-value"}`, "stdout_file"},
		{"duplicate_unrelated", `{"argv":["tool"],"other":1,"OTHER":2}`, ""},
	}
	for _, tc := range ambiguous {
		status, raw := post("c_ambiguous_"+tc.name, json.RawMessage(tc.params))
		if status != http.StatusBadRequest {
			t.Errorf("%s status=%d want=400 body=%s", tc.name, status, raw)
			continue
		}
		if code := errCode(t, raw); code != proto.BAD_REQUEST {
			t.Errorf("%s code=%s want=BAD_REQUEST", tc.name, code)
		}
		if tc.correct != "" && !strings.Contains(string(raw), tc.correct) {
			t.Errorf("%s missing canonical name %s: %s", tc.name, tc.correct, raw)
		}
		if strings.Contains(string(raw), "private-value") {
			t.Errorf("%s reflected parameter value: %s", tc.name, raw)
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
		wantParams, err := json.Marshal(map[string]any{"argv": argv})
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(msg.Params, wantParams) {
			t.Fatalf("wire params=%s want=%s", msg.Params, wantParams)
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

	// The same rule applies to another adapter's declared input and output.
	hEcho := startGateway(t)
	echoToken := hEcho.addDevice(t, "mac1")
	echoPeer := dialFakeNode(t, hEcho, "mac1", echoToken, map[string]string{"echo": "echo"})
	echoAgent := hEcho.createAgent(t, "mac1:echo")
	echoLease := leaseIDFrom(t, acquireBody(t, hEcho, echoAgent, map[string]any{"device": "mac1", "resource": "echo"}, http.StatusOK))
	for i, params := range []json.RawMessage{json.RawMessage(`{"PATH":"value"}`), json.RawMessage(`{"OUT_PATH":"value"}`), json.RawMessage(`{"message":1,"MESSAGE":2}`)} {
		raw := hEcho.do(t, echoAgent, "POST", "/v1/calls", map[string]any{"call_id": fmt.Sprintf("c_echo_bad_%d", i), "lease_id": echoLease, "resource": "echo", "tool": "echo", "wait": false, "params": params}, http.StatusBadRequest)
		if code := errCode(t, raw); code != proto.BAD_REQUEST {
			t.Fatalf("echo ambiguous code=%s", code)
		}
	}
	hEcho.do(t, echoAgent, "POST", "/v1/calls", map[string]any{"call_id": "c_echo_control", "lease_id": echoLease, "resource": "echo", "tool": "echo", "wait": false, "params": json.RawMessage(`{"message":{"nested":1,"NESTED":2}}`)}, http.StatusOK)
	echoFrame := echoPeer.readFrame(t, "echo control")
	for echoFrame.Type != "call" {
		echoFrame = echoPeer.readFrame(t, "echo control")
	}
	if echoFrame.CallID != "c_echo_control" {
		t.Fatalf("unexpected echo call frame: %s", echoFrame.CallID)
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
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	helperArgs := []string{binary, "-test.run=^TestExecFileReferencesAuthorizedBeforeDispatch$"}
	helperEnv := map[string]string{"ARU_EXEC_FILE_TEST_CHILD": "1"}
	raw := h2.do(t, caller2, "POST", "/v1/calls", map[string]any{"call_id": "c_real_exec", "lease_id": handle2, "resource": "exec", "tool": "exec", "params": map[string]any{"argv": append(append([]string{}, helperArgs...), proto.FileRefPrefix+upload.FileID), "env": helperEnv, "cwd": cwd}}, http.StatusOK)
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
	raw = h2.do(t, caller2, "POST", "/v1/calls", map[string]any{"call_id": "c_real_stdin", "lease_id": handle2, "resource": "exec", "tool": "exec", "params": map[string]any{"argv": helperArgs, "env": helperEnv, "stdin": proto.FileRefPrefix + upload.FileID, "cwd": cwd}}, http.StatusOK)
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	if result.Status != proto.CallSucceeded || result.Result.ExitCode != 0 || result.Result.Stdout != "authorized content" {
		t.Fatalf("real stdin result=%s", raw)
	}

}
