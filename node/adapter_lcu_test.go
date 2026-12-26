package node

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/adapter/lcu"
	"github.com/zlxlabs/agent-remote-use/gateway"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestLcuMCPHelperProcess(t *testing.T) {
	if os.Getenv("LCU_HELPER") != "1" {
		return
	}
	fixtureBytes, err := os.ReadFile(os.Getenv("LCU_FIXTURE"))
	if err != nil {
		os.Exit(91)
	}
	var fixture map[string]json.RawMessage
	if json.Unmarshal(fixtureBytes, &fixture) != nil {
		os.Exit(92)
	}
	captureLcuEvent(map[string]any{"event": "process_start"})
	marker := os.Getenv("LCU_EXIT_MARKER")
	go func() {
		for {
			if _, err := os.Stat(marker); err == nil {
				captureLcuEvent(map[string]any{"event": "unexpected_exit"})
				os.Exit(0)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	input := json.NewDecoder(os.Stdin)
	output := json.NewEncoder(os.Stdout)
	for {
		var request map[string]json.RawMessage
		if err := input.Decode(&request); err != nil {
			if err == io.EOF {
				captureLcuEvent(map[string]any{"event": "process_exit"})
				return
			}
			os.Exit(93)
		}
		captureLcuEvent(request)
		var method string
		_ = json.Unmarshal(request["method"], &method)
		if method == "" {
			continue
		}
		switch method {
		case "initialize":
			if helperLcuReply(output, fixture["initialize_response"], request["id"]) != nil {
				os.Exit(94)
			}
		case "notifications/initialized":
		case "tools/list":
			if helperLcuReply(output, fixture["tools_list_response"], request["id"]) != nil {
				os.Exit(95)
			}
		case "tools/call":
			var params struct {
				Name string `json:"name"`
			}
			if json.Unmarshal(request["params"], &params) != nil {
				os.Exit(96)
			}
			key := map[string]string{"js": "js_image_response_shape", "turn_ended": "turn_ended_response", "js_reset": "js_reset_response"}[params.Name]
			if params.Name == "js" {
				var elicitation map[string]json.RawMessage
				if json.Unmarshal(fixture["elicitation_native_app_request"], &elicitation) != nil || output.Encode(elicitation) != nil {
					os.Exit(97)
				}
				var approval map[string]json.RawMessage
				if input.Decode(&approval) != nil {
					os.Exit(98)
				}
				captureLcuEvent(approval)
			}
			response := cloneLcuReply(fixture[key], request["id"])
			if output.Encode(response) != nil {
				os.Exit(99)
			}
		default:
			os.Exit(100)
		}
	}
}

func captureLcuEvent(value any) {
	file, err := os.OpenFile(os.Getenv("LCU_CAPTURE"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		os.Exit(101)
	}
	defer file.Close()
	body, err := json.Marshal(value)
	if err != nil {
		os.Exit(102)
	}
	if _, err := file.Write(append(body, '\n')); err != nil {
		os.Exit(103)
	}
}

func helperLcuReply(output *json.Encoder, raw, id json.RawMessage) error {
	return output.Encode(cloneLcuReply(raw, id))
}

func cloneLcuReply(raw, id json.RawMessage) map[string]any {
	var value map[string]any
	_ = json.Unmarshal(raw, &value)
	var decodedID any
	_ = json.Unmarshal(id, &decodedID)
	value["id"] = decodedID
	return value
}

func writeLcuConfig(t *testing.T, dataDir, bin string) {
	t.Helper()
	body, err := json.Marshal(lcu.Config{Bin: bin, Version: "0.15.0", AppApproval: "session", MaxTimeoutMS: 30000})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, lcu.ConfigFile), body, 0o600); err != nil {
		t.Fatal(err)
	}
}

func withLcuTestOptions(t *testing.T, options ...lcu.Option) {
	t.Helper()
	previous := lcuTestOptionsForNode
	lcuTestOptionsForNode = func(*Node) []lcu.Option { return options }
	t.Cleanup(func() { lcuTestOptionsForNode = previous })
}

func TestAttachLcuConfigAndCleanupContract(t *testing.T) {
	t.Run("absent config stays unmounted", func(t *testing.T) {
		n, err := New(Config{GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "d", DataDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := n.inv["desktop:lcu"]; ok {
			t.Fatal("desktop:lcu must not mount without lcu.json")
		}
	})
	t.Run("non darwin config fails", func(t *testing.T) {
		dir := t.TempDir()
		bin := filepath.Join(dir, "lcu")
		if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		writeLcuConfig(t, dir, bin)
		withLcuTestOptions(t, lcu.WithGOOS("linux"), lcu.WithHomeDir("/tmp/u"))
		_, err := New(Config{GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "d", DataDir: dir})
		if !proto.Is(err, proto.TOOL_UNAVAILABLE) {
			t.Fatalf("non-darwin lcu config error=%v, want TOOL_UNAVAILABLE", err)
		}
	})
	t.Run("configured lcu mounts with cleanup", func(t *testing.T) {
		dir := t.TempDir()
		bin := filepath.Join(dir, "lcu")
		if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		writeLcuConfig(t, dir, bin)
		withLcuTestOptions(t, lcu.WithGOOS("darwin"), lcu.WithHomeDir("/tmp/u"), lcu.WithVersionCheck(func(string, string) error { return nil }))
		n, err := New(Config{GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "d", DataDir: dir})
		if err != nil {
			t.Fatal(err)
		}
		inv, ok := n.inv["desktop:lcu"]
		if !ok {
			t.Fatal("configured desktop:lcu invoker missing")
		}
		decl, ok := inv.(declSource)
		if !ok || decl.Decl().Name != "lcu" || decl.Decl().Resource != "desktop:lcu" {
			t.Fatalf("desktop:lcu declaration=%+v", inv)
		}
		if err := validateCleanupContract("desktop:lcu", inv); err != nil {
			t.Fatalf("validateCleanupContract: %v", err)
		}
		if got := resourceAdaptersOf(n.inv)["desktop:lcu"]; got != "lcu" {
			t.Fatalf("resource_adapters[desktop:lcu]=%q", got)
		}
	})
}

func TestLcuJsRequiresTrustedLeaseDir(t *testing.T) {
	err := (lcuCallAdapter{}).AuthorizeCall(&callEnv{}, CallContext{LeaseID: "L1"}, "js", []byte(`{"code":"return 1"}`))
	if err == nil || !strings.Contains(err.Error(), "LCU-WIRE-MISSING-LEASEDIR") {
		t.Fatalf("missing trusted lease directory error=%v", err)
	}
}

func TestLcuGatewayNodeEndToEnd(t *testing.T) {
	fixturePath, err := filepath.Abs(filepath.Join("..", "adapter", "lcu", "testdata", "macos-lcu-0.15.0", "recorded_frames.json"))
	if err != nil {
		t.Fatal(err)
	}
	fixtureBytes, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		ImageResponse struct {
			Result struct {
				Content []struct {
					Data string `json:"data"`
				} `json:"content"`
			} `json:"result"`
		} `json:"js_image_response_shape"`
	}
	if err := json.Unmarshal(fixtureBytes, &fixture); err != nil {
		t.Fatal(err)
	}
	wantJPEG, err := base64.StdEncoding.DecodeString(fixture.ImageResponse.Result.Content[1].Data)
	if err != nil {
		t.Fatal(err)
	}

	gatewayDir := t.TempDir()
	admin, err := gateway.Init(gatewayDir)
	if err != nil {
		t.Fatal(err)
	}
	g, err := gateway.Open(gatewayDir, lease.SystemClock{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := g.Close(); err != nil {
			t.Errorf("close gateway: %v", err)
		}
	}()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: g.Handler()}
	defer func() {
		if err := server.Close(); err != nil && err != http.ErrServerClosed {
			t.Errorf("close gateway HTTP server: %v", err)
		}
	}()
	go func() { _ = server.Serve(listener) }()
	serverURL := "http://" + listener.Addr().String()
	adminDevice := lcuDo(t, serverURL, admin, http.MethodPost, "/v1/admin/devices", map[string]any{"name": "mac1"}, http.StatusOK)
	var device struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(adminDevice, &device); err != nil {
		t.Fatal(err)
	}
	agentRaw := lcuDo(t, serverURL, admin, http.MethodPost, "/v1/admin/tokens", map[string]any{
		"kind": proto.KindAgent, "user": "lcu-test", "resources": "mac1:desktop:lcu",
	}, http.StatusOK)
	var agent struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(agentRaw, &agent); err != nil {
		t.Fatal(err)
	}

	nodeDir := t.TempDir()
	binary := filepath.Join(nodeDir, "fake-lcu")
	capture := filepath.Join(nodeDir, "frames.jsonl")
	exitMarker := filepath.Join(nodeDir, "unexpected-exit")
	testBinary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	quote := func(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'" }
	script := fmt.Sprintf("#!/bin/sh\nexport LCU_HELPER=1\nexport LCU_FIXTURE=%s\nexport LCU_CAPTURE=%s\nexport LCU_EXIT_MARKER=%s\nexport GORACE=\"${GORACE:+$GORACE }atexit_sleep_ms=0\"\nexec %s -test.run=^TestLcuMCPHelperProcess$ -- lcu-helper \"$@\"\n",
		quote(fixturePath), quote(capture), quote(exitMarker), quote(testBinary))
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	writeLcuConfig(t, nodeDir, binary)
	withLcuTestOptions(t, lcu.WithGOOS("darwin"), lcu.WithHomeDir("/tmp/u"), lcu.WithVersionCheck(func(string, string) error { return nil }))
	connected := make(chan struct{}, 1)
	n, err := New(Config{GatewayURL: serverURL, Token: device.Token, Device: "mac1", DataDir: nodeDir, Connected: connected})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- n.Run(ctx) }()
	defer func() {
		cancel()
		select {
		case <-runDone:
		case <-time.After(10 * time.Second):
			t.Error("node.Run did not stop; possible LCU child process leak")
		}
	}()
	select {
	case <-connected:
	case <-time.After(10 * time.Second):
		t.Fatal("node did not complete the real gateway hello")
	}

	firstLease := lcuAcquire(t, serverURL, agent.Token)
	instructions := lcuCall(t, serverURL, agent.Token, firstLease.Handle, "c_lcu_instructions", "instructions", `{}`)
	var instructionResult struct {
		Instructions string   `json:"instructions"`
		Tools        []string `json:"tools"`
	}
	if err := json.Unmarshal(instructions, &instructionResult); err != nil || !strings.Contains(instructionResult.Instructions, "initialized cua API") || len(instructionResult.Tools) != 4 {
		t.Fatalf("instructions result=%s err=%v", instructions, err)
	}
	jsResult := lcuCall(t, serverURL, agent.Token, firstLease.Handle, "c_lcu_js", "js", `{"code":"await cua.takeScreenshot()","timeout_ms":1200,"title":"inspect"}`)
	var output struct {
		Image1    string `json:"image_1"`
		Approvals []struct {
			Decision string `json:"decision"`
			Scope    string `json:"scope"`
		} `json:"approvals"`
	}
	if err := json.Unmarshal(jsResult, &output); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(output.Image1, "f_") || len(output.Approvals) != 1 || output.Approvals[0].Decision != "accept" || output.Approvals[0].Scope != "session" {
		t.Fatalf("js result=%s, expected uploaded file id and session approval", jsResult)
	}
	gotJPEG := lcuDoRaw(t, serverURL, agent.Token, http.MethodGet, "/v1/files/"+url.PathEscape(output.Image1)+"?lease="+url.QueryEscape(firstLease.Handle), nil, http.StatusOK)
	if !bytes.Equal(gotJPEG, wantJPEG) {
		t.Fatalf("file get bytes=%x, want recorded JPEG=%x", gotJPEG, wantJPEG)
	}
	frames := readLcuCapture(t, capture)
	assertLcuProducerPayloads(t, frames)
	lcuDo(t, serverURL, agent.Token, http.MethodPost, "/v1/leases/release", map[string]string{"lease_id": firstLease.Handle}, http.StatusOK)
	waitLcuResourceState(t, serverURL, admin, lease.StateAvailable)
	waitForLcuFrame(t, capture, func(frames []map[string]json.RawMessage) bool { return hasLcuCleanupOrder(frames) })

	secondLease := lcuAcquire(t, serverURL, agent.Token)
	lcuCall(t, serverURL, agent.Token, secondLease.Handle, "c_lcu_lost", "instructions", `{}`)
	if err := os.WriteFile(exitMarker, []byte("exit"), 0o600); err != nil {
		t.Fatal(err)
	}
	waitForLcuFrame(t, capture, func(frames []map[string]json.RawMessage) bool {
		for _, frame := range frames {
			var event string
			_ = json.Unmarshal(frame["event"], &event)
			if event == "unexpected_exit" {
				return true
			}
		}
		return false
	})
	status := waitLcuResourceState(t, serverURL, admin, lease.StateQuarantined)
	var statusState struct {
		Devices []struct {
			Resources []struct {
				Resource      string `json:"resource"`
				State         string `json:"state"`
				CausedByLease string `json:"caused_by_lease"`
			} `json:"resources"`
		} `json:"devices"`
	}
	if err := json.Unmarshal(status, &statusState); err != nil {
		t.Fatal(err)
	}
	causedByLostLease := false
	for _, device := range statusState.Devices {
		for _, resource := range device.Resources {
			if resource.Resource == "desktop:lcu" && resource.State == lease.StateQuarantined && resource.CausedByLease == secondLease.ID {
				causedByLostLease = true
			}
		}
	}
	leaseRaw := lcuDoRaw(t, serverURL, admin, http.MethodGet, "/v1/leases/"+url.PathEscape(secondLease.ID), nil, http.StatusOK)
	var lostLease struct {
		ReleasedAt int64 `json:"released_at"`
	}
	if err := json.Unmarshal(leaseRaw, &lostLease); err != nil {
		t.Fatal(err)
	}
	if lostLease.ReleasedAt == 0 || !causedByLostLease {
		t.Fatalf("unexpected resource_lost state: lease=%s status=%s", leaseRaw, status)
	}
}

type lcuLease struct {
	ID     string `json:"lease_id"`
	Handle string `json:"lease"`
}

func lcuAcquire(t *testing.T, serverURL, agent string) lcuLease {
	t.Helper()
	// #494 客户端前置生成句柄：请求体带 lease_id 与 holder_key_hash，网关
	// 响应不含 lease 字段，句柄取本地生成值。
	id, secret, err := proto.NewLeaseHandle()
	if err != nil {
		t.Fatal(err)
	}
	raw := lcuDo(t, serverURL, agent, http.MethodPost, "/v1/leases", map[string]any{
		"holder": "lcu-test", "device": "mac1", "resource": "desktop:lcu",
		"lease_id": id, "holder_key_hash": proto.HashLeaseSecret(secret),
	}, http.StatusOK)
	var out lcuLease
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	out.Handle = id + "." + secret
	return out
}

func lcuCall(t *testing.T, serverURL, agent, leaseHandle, callID, tool, params string) []byte {
	t.Helper()
	raw := lcuDo(t, serverURL, agent, http.MethodPost, "/v1/calls", map[string]any{
		"call_id": callID, "lease_id": leaseHandle, "resource": "desktop:lcu", "tool": tool, "params": json.RawMessage(params),
	}, http.StatusOK)
	var response struct {
		Status string          `json:"status"`
		Result json.RawMessage `json:"result"`
		Error  string          `json:"error"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		t.Fatal(err)
	}
	if response.Status != proto.CallSucceeded {
		t.Fatalf("lcu %s call status=%s error=%s", tool, response.Status, response.Error)
	}
	return response.Result
}

func lcuDo(t *testing.T, serverURL, token, method, path string, payload any, status int) []byte {
	t.Helper()
	return lcuDoRaw(t, serverURL, token, method, path, payload, status)
}

func lcuDoRaw(t *testing.T, serverURL, token, method, path string, payload any, status int) []byte {
	t.Helper()
	var body io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		body = bytes.NewReader(encoded)
	}
	request, err := http.NewRequest(method, serverURL+path, body)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	if payload != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != status {
		t.Fatalf("%s %s status=%d want=%d body=%s", method, path, response.StatusCode, status, data)
	}
	return data
}

func waitLcuResourceState(t *testing.T, serverURL, admin, want string) []byte {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		body := lcuDo(t, serverURL, admin, http.MethodGet, "/v1/status", nil, http.StatusOK)
		var status struct {
			Devices []struct {
				Resources []struct {
					Resource string `json:"resource"`
					State    string `json:"state"`
				} `json:"resources"`
			} `json:"devices"`
		}
		if err := json.Unmarshal(body, &status); err != nil {
			t.Fatal(err)
		}
		for _, device := range status.Devices {
			for _, resource := range device.Resources {
				if resource.Resource == "desktop:lcu" && resource.State == want {
					return body
				}
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("desktop:lcu never reached state %s", want)
	return nil
}

func readLcuCapture(t *testing.T, path string) []map[string]json.RawMessage {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	var frames []map[string]json.RawMessage
	for _, line := range bytes.Split(data, []byte{'\n'}) {
		if len(line) == 0 {
			continue
		}
		var frame map[string]json.RawMessage
		if err := json.Unmarshal(line, &frame); err != nil {
			t.Fatalf("decode captured LCU payload %q: %v", line, err)
		}
		frames = append(frames, frame)
	}
	return frames
}

func waitForLcuFrame(t *testing.T, path string, condition func([]map[string]json.RawMessage) bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if condition(readLcuCapture(t, path)) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("expected LCU frame sequence absent: %v", readLcuCapture(t, path))
}

func assertLcuProducerPayloads(t *testing.T, frames []map[string]json.RawMessage) {
	t.Helper()
	var jsArgs struct {
		Code      string `json:"code"`
		TimeoutMS int    `json:"timeout_ms"`
		Title     string `json:"title"`
	}
	var sawJS, sawApproval bool
	for _, frame := range frames {
		var method string
		_ = json.Unmarshal(frame["method"], &method)
		if method == "tools/call" {
			var params struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			}
			if err := json.Unmarshal(frame["params"], &params); err != nil {
				t.Fatal(err)
			}
			if params.Name == "js" {
				if err := json.Unmarshal(params.Arguments, &jsArgs); err != nil {
					t.Fatal(err)
				}
				sawJS = true
			}
		}
		var result struct {
			Action string `json:"action"`
			Meta   struct {
				Persist string `json:"persist"`
			} `json:"_meta"`
		}
		if json.Unmarshal(frame["result"], &result) == nil && result.Action == "accept" && result.Meta.Persist == "session" {
			sawApproval = true
		}
	}
	if !sawJS || jsArgs.Code != "await cua.takeScreenshot()" || jsArgs.TimeoutMS != 1200 || jsArgs.Title != "inspect" {
		t.Fatalf("actual upstream js payload not preserved: seen=%t args=%+v", sawJS, jsArgs)
	}
	if !sawApproval {
		t.Fatalf("actual elicitation response did not approve session: frames=%v", frames)
	}
}

func hasLcuCleanupOrder(frames []map[string]json.RawMessage) bool {
	jsIndex, endedIndex, resetIndex, exitIndex := -1, -1, -1, -1
	for i, frame := range frames {
		var event string
		_ = json.Unmarshal(frame["event"], &event)
		if event == "process_exit" && jsIndex >= 0 && exitIndex < 0 {
			exitIndex = i
		}
		var method string
		_ = json.Unmarshal(frame["method"], &method)
		if method != "tools/call" {
			continue
		}
		var params struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(frame["params"], &params) != nil {
			continue
		}
		if params.Name == "js" && jsIndex < 0 {
			jsIndex = i
		}
		if params.Name == "turn_ended" && jsIndex >= 0 && endedIndex < 0 {
			endedIndex = i
		}
		if params.Name == "js_reset" && endedIndex >= 0 && resetIndex < 0 {
			resetIndex = i
		}
	}
	return jsIndex >= 0 && endedIndex > jsIndex && resetIndex > endedIndex && exitIndex > resetIndex
}
