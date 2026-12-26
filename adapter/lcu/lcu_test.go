package lcu

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestLCUHelperProcess(t *testing.T) {
	if os.Getenv("LCU_HELPER") != "1" {
		return
	}
	if addr := os.Getenv("LCU_LAUNCH_GATE"); addr != "" {
		helperLCULauncher(addr)
		os.Exit(23)
	}
	fixtureBytes, err := os.ReadFile(os.Getenv("LCU_FIXTURE"))
	if err != nil {
		os.Exit(91)
	}
	var fixture map[string]json.RawMessage
	if json.Unmarshal(fixtureBytes, &fixture) != nil {
		os.Exit(92)
	}
	capture, err := os.OpenFile(os.Getenv("LCU_CAPTURE"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		os.Exit(93)
	}
	defer capture.Close()
	input := json.NewDecoder(os.Stdin)
	output := json.NewEncoder(os.Stdout)
	didJS := false
	for {
		var raw json.RawMessage
		if err := input.Decode(&raw); err != nil {
			if err == io.EOF {
				// 标记文件存在时模拟不响应 stdin 关闭的上游：真的挂着不退出。
				// 用文件而非环境变量，测试才能让 Start 的探针正常退出、只挂住
				// 租约会话的 worker。
				if path := os.Getenv("LCU_IGNORE_EOF_FILE"); path != "" {
					if _, statErr := os.Stat(path); statErr == nil {
						for {
							time.Sleep(time.Minute)
						}
					}
				}
				if didJS && os.Getenv("LCU_EXIT_CODE") != "" {
					code, _ := strconv.Atoi(os.Getenv("LCU_EXIT_CODE"))
					os.Exit(code)
				}
				return
			}
			os.Exit(94)
		}
		var req map[string]json.RawMessage
		if json.Unmarshal(raw, &req) != nil {
			os.Exit(94)
		}
		if _, err := capture.Write(append(raw, '\n')); err != nil {
			os.Exit(95)
		}
		var method string
		_ = json.Unmarshal(req["method"], &method)
		if method == "" {
			continue
		}
		switch method {
		case "initialize":
			if helperReply(output, fixture["initialize_response"], req["id"]) != nil {
				os.Exit(96)
			}
		case "notifications/initialized":
		case "tools/list":
			if os.Getenv("LCU_EXIT_BEFORE_LIST_REPLY") == "1" {
				os.Exit(0) // Do not let the Go test runner write PASS to MCP stdout.
			}
			if helperReply(output, fixture["tools_list_response"], req["id"]) != nil {
				os.Exit(97)
			}
			if os.Getenv("LCU_EXIT_AFTER_LIST") == "1" {
				return
			}
		case "tools/call":
			var params struct {
				Name string `json:"name"`
			}
			if json.Unmarshal(req["params"], &params) != nil {
				os.Exit(98)
			}
			key := map[string]string{"js": "js_image_response_shape", "turn_ended": "turn_ended_response", "js_reset": "js_reset_response"}[params.Name]
			if params.Name == "js" {
				if addr := os.Getenv("LCU_JS_GATE"); !didJS && addr != "" && !helperJSGate(addr, input) {
					return
				}
				didJS = true
				if os.Getenv("LCU_NO_ELICITATION") != "1" {
					var elicitation map[string]json.RawMessage
					if json.Unmarshal(fixture["elicitation_native_app_request"], &elicitation) != nil {
						os.Exit(99)
					}
					if err := output.Encode(elicitation); err != nil {
						os.Exit(100)
					}
					var approval json.RawMessage
					if err := input.Decode(&approval); err != nil {
						os.Exit(101)
					}
					if _, err := capture.Write(append(approval, '\n')); err != nil {
						os.Exit(102)
					}
				}
				if os.Getenv("LCU_BLOCK_READY") != "" {
					if err := os.WriteFile(os.Getenv("LCU_BLOCK_READY"), []byte("ready"), 0600); err != nil {
						os.Exit(103)
					}
					deadline := time.Now().Add(30 * time.Second)
					for {
						if _, err := os.Stat(os.Getenv("LCU_BLOCK_RELEASE")); err == nil {
							break
						}
						if time.Now().After(deadline) {
							os.Exit(104)
						}
						time.Sleep(time.Millisecond)
					}
				}
			}
			if failName := os.Getenv("LCU_FAIL_TOOL"); failName == params.Name {
				response := map[string]any{"jsonrpc": "2.0", "id": req["id"], "result": map[string]any{"content": []any{}, "isError": true}}
				if err := output.Encode(response); err != nil {
					os.Exit(105)
				}
				continue
			}
			response := cloneReply(fixture[key], req["id"])
			if params.Name == "js" && os.Getenv("LCU_IMAGE_COUNT") != "" {
				count, _ := strconv.Atoi(os.Getenv("LCU_IMAGE_COUNT"))
				response = helperImages(response, count)
			}
			if err := output.Encode(response); err != nil {
				os.Exit(106)
			}
			if params.Name == "js" && os.Getenv("LCU_EXIT_AFTER_JS") == "1" {
				return
			}
		default:
			os.Exit(107)
		}
	}
}

func helperReply(out *json.Encoder, raw, id json.RawMessage) error {
	return out.Encode(cloneReply(raw, id))
}
func cloneReply(raw, id json.RawMessage) map[string]any {
	var value map[string]any
	_ = json.Unmarshal(raw, &value)
	if len(id) != 0 {
		var decoded any
		_ = json.Unmarshal(id, &decoded)
		value["id"] = decoded
	}
	return value
}
func helperImages(value map[string]any, count int) map[string]any {
	result := value["result"].(map[string]any)
	content := result["content"].([]any)
	image := content[1].(map[string]any)
	images := []any{content[0]}
	for i := 0; i < count; i++ {
		images = append(images, image)
	}
	result["content"] = images
	return value
}

func newTestAdapter(t *testing.T, approval string, extras ...string) (*Adapter, string) {
	t.Helper()
	dir := t.TempDir()
	capture := filepath.Join(dir, "frames.jsonl")
	binary := filepath.Join(dir, "fake-lcu")
	testBinary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	fixture, err := filepath.Abs("testdata/macos-lcu-0.15.0/recorded_frames.json")
	if err != nil {
		t.Fatal(err)
	}
	var env strings.Builder
	fmt.Fprintf(&env, "LCU_HELPER=1 LCU_FIXTURE=%s LCU_CAPTURE=%s", shellQuote(fixture), shellQuote(capture))
	for i := 0; i+1 < len(extras); i += 2 {
		fmt.Fprintf(&env, " %s=%s", extras[i], shellQuote(extras[i+1]))
	}
	script := fmt.Sprintf("#!/bin/sh\nexport GORACE=\"${GORACE:+$GORACE }atexit_sleep_ms=0\"\nprintf '{\"process_argc\":%%s}\\n' \"$#\" >> %s\n%s exec %s -test.run=^TestLCUHelperProcess$ -- lcu-helper \"$@\"\n", shellQuote(capture), env.String(), shellQuote(testBinary))
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	a, err := New(Config{Bin: binary, Version: "0.15.0", AppApproval: approval, MaxTimeoutMS: 30000},
		WithGOOS("darwin"), WithHomeDir("/tmp/u"), WithVersionCheck(func(string, string) error { return nil }))
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a, capture
}

func shellQuote(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'" }

func TestMCPClientAcceptsLargeResponseFrame(t *testing.T) {
	clientInput, serverOutput := io.Pipe()
	serverInput, clientOutput := io.Pipe()
	defer clientInput.Close()
	defer serverOutput.Close()
	defer serverInput.Close()
	defer clientOutput.Close()
	client := newMCPClient(clientInput, clientOutput, nil)
	body := strings.Repeat("x", 256<<10)
	go func() {
		var request map[string]json.RawMessage
		if json.NewDecoder(serverInput).Decode(&request) != nil {
			return
		}
		response := map[string]any{"jsonrpc": "2.0", "id": request["id"], "result": map[string]string{"large": body}}
		_ = json.NewEncoder(serverOutput).Encode(response)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err := client.call(ctx, "tools/list", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(result, []byte(body)) {
		t.Fatalf("large MCP response length=%d did not contain full %d-byte body", len(result), len(body))
	}
	client.fail(io.EOF)
}

func TestDeclarationContract(t *testing.T) {
	d := (&Adapter{}).Decl()
	if d.Name != "lcu" || d.Resource != "desktop:lcu" || len(d.Actions) != 3 {
		t.Fatalf("declaration=%+v", d)
	}
	if got := []string{d.Actions[0].Name, d.Actions[1].Name, d.Actions[2].Name}; !reflect.DeepEqual(got, []string{"instructions", "js", "js_reset"}) {
		t.Fatalf("actions=%v", got)
	}
	js := d.Actions[1]
	if !reflect.DeepEqual(js.FileFields.Output, []string{"image_1", "image_2", "image_3", "image_4"}) || !reflect.DeepEqual(js.AuditPlainFields, []string{"timeout_ms"}) || js.Abortable {
		t.Fatalf("js declaration=%+v", js)
	}
}

func TestElicitationPolicyTable(t *testing.T) {
	fixture, err := os.ReadFile("testdata/macos-lcu-0.15.0/recorded_frames.json")
	if err != nil {
		t.Fatal(err)
	}
	var recorded map[string]json.RawMessage
	if err := json.Unmarshal(fixture, &recorded); err != nil {
		t.Fatal(err)
	}
	var elicitationFrame map[string]json.RawMessage
	if err := json.Unmarshal(recorded["elicitation_native_app_request"], &elicitationFrame); err != nil {
		t.Fatal(err)
	}
	request := elicitationFrame["params"]
	cases := []struct {
		name, policy string
		deny         []string
		mutate       func(map[string]any)
		want         string
		persist      string
	}{
		{name: "session accepts", policy: "session", want: "accept", persist: "session"},
		{name: "cancel policy", policy: "cancel", want: "cancel"},
		{name: "always accepts", policy: "always", want: "accept", persist: "always"},
		{name: "deny bundle", policy: "session", deny: []string{"com.apple.finder"}, want: "decline"},
		{name: "unknown mode", policy: "session", mutate: func(m map[string]any) { m["mode"] = "url" }, want: "cancel"},
		{name: "unknown schema", policy: "session", mutate: func(m map[string]any) {
			m["requestedSchema"] = map[string]any{"type": "object", "properties": map[string]any{"password": map[string]any{"type": "string"}}}
		}, want: "cancel"},
		{name: "unknown metadata field", policy: "session", mutate: func(m map[string]any) { m["_meta"].(map[string]any)["unexpected"] = true }, want: "cancel"},
		{name: "missing app", policy: "session", mutate: func(m map[string]any) { delete(m["_meta"].(map[string]any)["tool_params"].(map[string]any), "app") }, want: "cancel"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var payload map[string]any
			if err := json.Unmarshal(request, &payload); err != nil {
				t.Fatal(err)
			}
			if tc.mutate != nil {
				tc.mutate(payload)
			}
			b, _ := json.Marshal(payload)
			a := &Adapter{cfg: Config{AppApproval: tc.policy, DenyBundleIDs: tc.deny}}
			s := &leaseSession{}
			s.inJS = true
			response := a.elicitationDecision(s, b)
			if response["action"] != tc.want {
				t.Fatalf("response=%v want action %q", response, tc.want)
			}
			if tc.persist != "" {
				meta := response["_meta"].(map[string]any)
				if meta["persist"] != tc.persist || !reflect.DeepEqual(response["content"], map[string]any{}) {
					t.Fatalf("accept response=%v", response)
				}
				if s.sessionID != "lcu-466ecb46-40c3-473b-85cb-9be702ac9773" || s.turnID != "lcu-466ecb46-40c3-473b-85cb-9be702ac9773-connection" {
					t.Fatalf("turn metadata=%q/%q", s.sessionID, s.turnID)
				}
			}
		})
	}
}

func TestValidateCallParamsTable(t *testing.T) {
	for _, tc := range []struct {
		name, tool, raw string
		max             int
		wantErr         bool
		timeout         int
		wantArgs        map[string]any
	}{
		{name: "default js timeout", tool: "js", raw: `{"code":"return 1"}`, max: 30000, timeout: DefaultTimeoutMS, wantArgs: map[string]any{"code": "return 1", "timeout_ms": DefaultTimeoutMS}},
		{name: "default clamps to configured maximum", tool: "js", raw: `{"code":"return 1"}`, max: 1000, timeout: 1000, wantArgs: map[string]any{"code": "return 1", "timeout_ms": 1000}},
		{name: "accepted max timeout", tool: "js", raw: `{"code":"x","timeout_ms":30000,"title":"go"}`, max: 30000, timeout: 30000, wantArgs: map[string]any{"code": "x", "timeout_ms": 30000, "title": "go"}},
		{name: "over max timeout", tool: "js", raw: `{"code":"x","timeout_ms":30001}`, max: 30000, wantErr: true},
		{name: "fractional timeout", tool: "js", raw: `{"code":"x","timeout_ms":1.5}`, max: 30000, wantErr: true},
		{name: "unknown param", tool: "js", raw: `{"code":"x","chrome":true}`, max: 30000, wantErr: true},
		{name: "missing code", tool: "js", raw: `{}`, max: 30000, wantErr: true},
		{name: "too long title", tool: "js", raw: `{"code":"x","title":"` + strings.Repeat("x", 81) + `"}`, max: 30000, wantErr: true},
		{name: "instructions ignores args", tool: "instructions", raw: `{"x":1}`, max: 30000, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args, timeout, err := validateCallParams(tc.tool, []byte(tc.raw), tc.max)
			if (err != nil) != tc.wantErr {
				t.Fatalf("error=%v wantErr=%v", err, tc.wantErr)
			}
			if err == nil && tc.timeout != 0 && timeout != tc.timeout {
				t.Fatalf("timeout=%d want=%d", timeout, tc.timeout)
			}
			if err == nil && tc.wantArgs != nil && !reflect.DeepEqual(args, tc.wantArgs) {
				t.Fatalf("upstream args=%v want=%v", args, tc.wantArgs)
			}
		})
	}
}

func TestHealthRecoversLCUHandshakeAfterCooldown(t *testing.T) {
	dir := t.TempDir()
	capture := filepath.Join(dir, "frames.jsonl")
	bin, _ := helperBinary(t, dir, capture, []string{"LCU_EXIT_BEFORE_LIST_REPLY", "1"})
	checks := 0
	a, err := New(Config{Bin: bin, Version: "0.15.0", AppApproval: "session"}, WithGOOS("darwin"), WithHomeDir("/tmp/u"), WithVersionCheck(func(string, string) error {
		checks++
		return nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	first := a.Start()
	if !proto.Is(first, proto.TOOL_UNAVAILABLE) || !strings.Contains(first.Error(), "startup handshake") {
		t.Fatalf("Start=%v, want unavailable handshake", first)
	}
	repaired, _ := helperBinary(t, t.TempDir(), capture, nil)
	if err := os.Rename(repaired, bin); err != nil {
		t.Fatal(err)
	}
	if err := a.Health(); err != first || checks != 1 {
		t.Fatalf("Health during cooldown=%v; version checks=%d", err, checks)
	}
	info := CallInfo{LeaseID: "L1"}
	if _, err := a.InvokeCall(info, "instructions", nil); !proto.Is(err, proto.TOOL_UNAVAILABLE) {
		t.Fatalf("InvokeCall before recovery=%v, want TOOL_UNAVAILABLE", err)
	}
	a.retryAt = time.Now().Add(-time.Second)
	for i := 0; i < 2; i++ {
		if err := a.Health(); err != nil {
			t.Fatalf("Health after repair: %v", err)
		}
		if _, err := a.InvokeCall(info, "instructions", nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if err := a.Health(); !proto.Is(err, proto.TOOL_UNAVAILABLE) {
		t.Fatalf("Health after Close=%v, want TOOL_UNAVAILABLE", err)
	}
	var calls []string
	for _, f := range readCapturedFrames(t, capture) {
		if argc, ok := f["process_argc"]; ok {
			if string(argc) != "0" {
				t.Fatalf("LCU argv count=%s, want zero", argc)
			}
			calls = append(calls, "exec")
		} else {
			var method string
			if err := json.Unmarshal(f["method"], &method); err != nil {
				t.Fatal(err)
			}
			calls = append(calls, method)
		}
	}
	want := []string{
		"exec", "initialize", "notifications/initialized", "tools/list", // failed startup
		"exec", "initialize", "notifications/initialized", "tools/list", // repaired startup
		"exec", "initialize", "notifications/initialized", "tools/list", "tools/call", // one lease worker and cleanup
	}
	if checks != 2 || !reflect.DeepEqual(calls, want) {
		t.Fatalf("version checks=%d; captured methods=%v, want 2 and %v", checks, calls, want)
	}
}

func TestRecordedFramesCrossProcessAndOrderedCleanup(t *testing.T) {
	a, capture := newTestAdapter(t, "session")
	leaseDir := t.TempDir()
	params := []byte(`{"code":"await cua.takeScreenshot()","timeout_ms":1200,"title":"inspect"}`)
	result, err := a.InvokeCall(CallInfo{LeaseID: "lease-1", DispatchID: "dispatch-1", LeaseDir: leaseDir}, "js", params)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(result, []byte("/9j/4AAQ")) || bytes.Contains(result, []byte("base64")) {
		t.Fatalf("image data leaked in response: %s", result)
	}
	var output map[string]any
	if err := json.Unmarshal(result, &output); err != nil {
		t.Fatal(err)
	}
	imagePath, ok := output["image_1"].(string)
	if !ok || !filepath.IsAbs(imagePath) {
		t.Fatalf("image_1=%v", output["image_1"])
	}
	approvalSummary, ok := output["approvals"].([]any)
	if !ok || len(approvalSummary) != 1 || !reflect.DeepEqual(approvalSummary[0], map[string]any{"bundle_id": "com.apple.finder", "decision": "accept", "scope": "session"}) {
		t.Fatalf("approval summary=%v", output["approvals"])
	}
	image, err := os.ReadFile(imagePath)
	if err != nil {
		t.Fatal(err)
	}
	wantImage, err := base64.StdEncoding.DecodeString("/9j/4AAQSkZJRgABAQAASABIAAD/2wBDAP//////////////////////////////////////////////////////////////////////////////////////wgALCAABAAEBAREA/8QAFBABAAAAAAAAAAAAAAAAAAAAAP/aAAgBAQABPxA=")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(image, wantImage) {
		t.Fatalf("written image=%x want=%x", image, wantImage)
	}
	instructions, err := a.InvokeCall(CallInfo{LeaseID: "lease-2"}, "instructions", []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(instructions, []byte("initialized cua API")) {
		t.Fatalf("instructions response=%s", instructions)
	}
	if err := a.CleanupSession("lease-1", "desktop:lcu"); err != nil {
		t.Fatalf("CleanupSession: %v", err)
	}
	frames := readCapturedFrames(t, capture)
	var names []string
	var approval map[string]any
	processArgvAssertions := 0
	for _, frame := range frames {
		if rawArgc, ok := frame["process_argc"]; ok {
			var argc int
			if err := json.Unmarshal(rawArgc, &argc); err != nil || argc != 0 {
				t.Fatalf("lcu process argc=%s want 0", rawArgc)
			}
			processArgvAssertions++
		}
		var method string
		_ = json.Unmarshal(frame["method"], &method)
		if method == "tools/call" {
			var params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			_ = json.Unmarshal(frame["params"], &params)
			names = append(names, params.Name)
			if params.Name == "js" {
				if !reflect.DeepEqual(params.Arguments, map[string]any{"code": "await cua.takeScreenshot()", "timeout_ms": float64(1200), "title": "inspect"}) {
					t.Fatalf("producer js arguments=%v", params.Arguments)
				}
			}
			if params.Name == "turn_ended" && !reflect.DeepEqual(params.Arguments, map[string]any{"hook_event_name": "Stop", "session_id": "lcu-466ecb46-40c3-473b-85cb-9be702ac9773", "turn_id": "lcu-466ecb46-40c3-473b-85cb-9be702ac9773-connection"}) {
				t.Fatalf("producer turn_ended=%v", params.Arguments)
			}
		} else if method == "initialize" {
			var params map[string]any
			_ = json.Unmarshal(frame["params"], &params)
			if params["protocolVersion"] != "2025-06-18" {
				t.Fatalf("initialize params=%v", params)
			}
			if !reflect.DeepEqual(params["capabilities"], map[string]any{"elicitation": map[string]any{}}) {
				t.Fatalf("initialize capabilities=%v", params["capabilities"])
			}
		} else if method == "notifications/initialized" {
			if _, exists := frame["id"]; exists {
				t.Fatalf("initialized notification has id: %s", frame)
			}
		} else if method == "" {
			var result struct {
				Action  string         `json:"action"`
				Content map[string]any `json:"content"`
				Meta    map[string]any `json:"_meta"`
			}
			if json.Unmarshal(frame["result"], &result) == nil && result.Action != "" {
				approval = map[string]any{"action": result.Action, "content": result.Content, "_meta": result.Meta}
			}
		}
	}
	if processArgvAssertions == 0 {
		t.Fatal("fake lcu did not verify zero process arguments")
	}
	if !reflect.DeepEqual(names, []string{"js", "turn_ended", "js_reset"}) {
		t.Fatalf("tools/call order=%v", names)
	}
	if approval == nil || approval["action"] != "accept" || !reflect.DeepEqual(approval["content"], map[string]any{}) || !reflect.DeepEqual(approval["_meta"], map[string]any{"persist": "session"}) {
		t.Fatalf("elicitation response=%v", approval)
	}
}

func TestCleanupWithoutTurnMetadataUsesReset(t *testing.T) {
	a, capture := newTestAdapter(t, "session", "LCU_NO_ELICITATION", "1")
	_, err := a.InvokeCall(CallInfo{LeaseID: "lease-no-turn", DispatchID: "dispatch-no-turn", LeaseDir: t.TempDir()}, "js", []byte(`{"code":"await cua.getState()"}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := a.CleanupSession("lease-no-turn", resourceName); err != nil {
		t.Fatalf("cleanup without elicitation turn metadata: %v", err)
	}
	var calls []string
	for _, frame := range readCapturedFrames(t, capture) {
		var method string
		_ = json.Unmarshal(frame["method"], &method)
		if method == "tools/call" {
			var params struct {
				Name string `json:"name"`
			}
			_ = json.Unmarshal(frame["params"], &params)
			calls = append(calls, params.Name)
		}
	}
	if !reflect.DeepEqual(calls, []string{"js", "js_reset"}) {
		t.Fatalf("no-turn cleanup calls=%v, want js then js_reset", calls)
	}
}

func TestJSErrorPreservesRecordedText(t *testing.T) {
	data, err := os.ReadFile("testdata/macos-lcu-0.15.0/recorded_frames.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture map[string]json.RawMessage
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	var frame struct {
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(fixture["js_forbidden_app_response"], &frame); err != nil {
		t.Fatal(err)
	}
	_, err = (&Adapter{}).processToolResult(frame.Result, CallInfo{}, &leaseSession{})
	const want = "LCU js error: Computer Use is not allowed to use the app 'com.apple.Terminal' for safety reasons."
	if err == nil || err.Error() != want {
		t.Fatalf("js error=%v want=%q", err, want)
	}
}

func TestMultipleImageSlots(t *testing.T) {
	a, _ := newTestAdapter(t, "session", "LCU_IMAGE_COUNT", "3")
	leaseDir := t.TempDir()
	result, err := a.InvokeCall(CallInfo{LeaseID: "lease-images", DispatchID: "dispatch-images", LeaseDir: leaseDir}, "js", []byte(`{"code":"many screenshots"}`))
	if err != nil {
		t.Fatal(err)
	}
	var output map[string]any
	if err := json.Unmarshal(result, &output); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		path, ok := output[fmt.Sprintf("image_%d", i)].(string)
		if !ok || !filepath.IsAbs(path) {
			t.Fatalf("image_%d=%v", i, output[fmt.Sprintf("image_%d", i)])
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("image_%d file: %v", i, err)
		}
	}
	if _, exists := output["images_omitted"]; exists {
		t.Fatalf("unexpected omitted count: %v", output)
	}
	if err := a.CleanupSession("lease-images", resourceName); err != nil {
		t.Fatal(err)
	}
}

func TestImageOverflowAndNoBase64Leak(t *testing.T) {
	a, _ := newTestAdapter(t, "session", "LCU_IMAGE_COUNT", "5")
	result, err := a.InvokeCall(CallInfo{LeaseID: "lease-overflow", DispatchID: "dispatch-overflow", LeaseDir: t.TempDir()}, "js", []byte(`{"code":"screenshot"}`))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(result, []byte("/9j/4AAQ")) {
		t.Fatalf("base64 leaked: %s", result)
	}
	var out map[string]any
	if err := json.Unmarshal(result, &out); err != nil {
		t.Fatal(err)
	}
	if out["images_omitted"] != float64(1) || out["image_1"] == nil || out["image_4"] == nil || out["image_5"] != nil {
		t.Fatalf("image slots=%v", out)
	}
	if err := a.CleanupSession("lease-overflow", resourceName); err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentLeaseCallReturnsBusy(t *testing.T) {
	dir := t.TempDir()
	ready, release := filepath.Join(dir, "js-ready"), filepath.Join(dir, "js-release")
	a, capture := newTestAdapter(t, "session", "LCU_BLOCK_READY", ready, "LCU_BLOCK_RELEASE", release)
	firstDone := make(chan error, 1)
	info := CallInfo{LeaseID: "lease-busy", DispatchID: "dispatch-busy", LeaseDir: t.TempDir()}
	params := []byte(`{"code":"busy test"}`)
	go func() {
		_, err := a.InvokeCall(info, "js", params)
		firstDone <- err
	}()
	defer func() { _ = os.WriteFile(release, []byte("release"), 0600) }()
	waitForFile(t, ready)
	_, err := a.InvokeCall(CallInfo{LeaseID: "lease-busy"}, "instructions", []byte(`{}`))
	if !proto.Is(err, proto.BUSY) {
		t.Fatalf("concurrent call error=%v want BUSY", err)
	}
	if _, err := a.InvokeCall(info, "js", params); !proto.Is(err, proto.BUSY) {
		t.Fatalf("concurrent js error=%v want BUSY", err)
	}
	if err := os.WriteFile(release, []byte("release"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := <-firstDone; err != nil {
		t.Fatalf("first js call: %v", err)
	}
	assertJSCapture(t, capture, `{"code":"busy test","timeout_ms":20000}`)
	if err := a.CleanupSession("lease-busy", resourceName); err != nil {
		t.Fatal(err)
	}
}

func waitForFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", filepath.Base(path))
		}
		time.Sleep(time.Millisecond)
	}
}

func TestCleanupFailureDoesNotPretendClean(t *testing.T) {
	for _, tc := range []struct {
		name, env, value string
		wantCalls        []string
	}{
		{name: "turn ended failure stops before reset", env: "LCU_FAIL_TOOL", value: "turn_ended", wantCalls: []string{"js", "turn_ended"}},
		{name: "reset failure stops before exit", env: "LCU_FAIL_TOOL", value: "js_reset", wantCalls: []string{"js", "turn_ended", "js_reset"}},
		{name: "nonzero process exit is failure", env: "LCU_EXIT_CODE", value: "23", wantCalls: []string{"js", "turn_ended", "js_reset"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, capture := newTestAdapter(t, "session", tc.env, tc.value)
			leaseID := "lease-fail"
			_, err := a.InvokeCall(CallInfo{LeaseID: leaseID, DispatchID: "dispatch-fail", LeaseDir: t.TempDir()}, "js", []byte(`{"code":"touch"}`))
			if err != nil {
				t.Fatal(err)
			}
			err = a.CleanupSession(leaseID, resourceName)
			if err == nil || !strings.Contains(err.Error(), "LCU-CLEANUP-FAILED") {
				t.Fatalf("cleanup error=%v", err)
			}
			frames := readCapturedFrames(t, capture)
			var calls []string
			for _, frame := range frames {
				var method string
				_ = json.Unmarshal(frame["method"], &method)
				if method == "tools/call" {
					var p struct {
						Name string `json:"name"`
					}
					_ = json.Unmarshal(frame["params"], &p)
					calls = append(calls, p.Name)
				}
			}
			if !reflect.DeepEqual(calls, tc.wantCalls) {
				t.Fatalf("cleanup calls=%v want=%v", calls, tc.wantCalls)
			}
			if tc.env != "LCU_EXIT_CODE" {
				if second := a.CleanupSession(leaseID, resourceName); second == nil || !strings.Contains(second.Error(), "LCU-CLEANUP-FAILED") {
					t.Fatalf("retry cleanup error=%v", second)
				}
			}
			forceStopFakeSession(a, leaseID)
		})
	}
}

func forceStopFakeSession(a *Adapter, leaseID string) {
	a.mu.Lock()
	s := a.sessions[leaseID]
	delete(a.sessions, leaseID)
	a.mu.Unlock()
	if s != nil && s.worker != nil {
		_ = s.worker.close()
	}
}

func TestUnexpectedExitTriggersOnLost(t *testing.T) {
	lost := make(chan string, 1)
	dir := t.TempDir()
	capture := filepath.Join(dir, "capture")
	binary, fixture := helperBinary(t, dir, capture, []string{"LCU_EXIT_AFTER_JS", "1"})
	a, err := New(Config{Bin: binary, Version: "0.15.0", AppApproval: "session"}, WithGOOS("darwin"), WithHomeDir("/tmp/u"), WithOnLost(func(resource, lease string) { lost <- resource + ":" + lease }), WithVersionCheck(func(string, string) error { return nil }))
	if err != nil {
		t.Fatal(err)
	}
	_ = fixture
	if err := a.Start(); err != nil {
		t.Fatal(err)
	}
	if _, err := a.InvokeCall(CallInfo{LeaseID: "lease-lost", DispatchID: "dispatch-lost", LeaseDir: t.TempDir()}, "js", []byte(`{"code":"touch"}`)); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-lost:
		if got != "desktop:lcu:lease-lost" {
			t.Fatalf("OnLost=%q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("unexpected lcu process exit did not trigger OnLost")
	}
	_ = a.CleanupSession("lease-lost", resourceName)
}

func helperBinary(t *testing.T, dir, capture string, extras []string) (string, string) {
	t.Helper()
	testBinary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	fixture, err := filepath.Abs("testdata/macos-lcu-0.15.0/recorded_frames.json")
	if err != nil {
		t.Fatal(err)
	}
	var env strings.Builder
	fmt.Fprintf(&env, "LCU_HELPER=1 LCU_FIXTURE=%s LCU_CAPTURE=%s", shellQuote(fixture), shellQuote(capture))
	for i := 0; i+1 < len(extras); i += 2 {
		fmt.Fprintf(&env, " %s=%s", extras[i], shellQuote(extras[i+1]))
	}
	binary := filepath.Join(dir, "lcu-helper")
	script := fmt.Sprintf("#!/bin/sh\nexport GORACE=\"${GORACE:+$GORACE }atexit_sleep_ms=0\"\nprintf '{\"process_argc\":%%s}\\n' \"$#\" >> %s\n%s exec %s -test.run=^TestLCUHelperProcess$ -- lcu-helper \"$@\"\n", shellQuote(capture), env.String(), shellQuote(testBinary))
	if err := os.WriteFile(binary, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	return binary, fixture
}

func readCapturedFrames(t *testing.T, path string) []map[string]json.RawMessage {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var frames []map[string]json.RawMessage
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 4096), 16<<20)
	for scanner.Scan() {
		var frame map[string]json.RawMessage
		if err := json.Unmarshal(scanner.Bytes(), &frame); err != nil {
			t.Fatal(err)
		}
		frames = append(frames, frame)
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	return frames
}

// 上游忽略 stdin 关闭时 CleanupSession 必须有界返回：它在节点回收与管理员
// clear 的关键路径上，卡住就把两者一起锁死到重启节点（#449 C2）。改坏 worker
// close 的有界等待会红：清理不再返回。
func TestCleanupSessionKillsUnresponsiveWorker(t *testing.T) {
	ignoreEOF := filepath.Join(t.TempDir(), "ignore-stdin-close")
	a, _ := newTestAdapter(t, "session", "LCU_IGNORE_EOF_FILE", ignoreEOF)
	if err := os.WriteFile(ignoreEOF, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	leaseID := "lease-unresponsive"
	if _, err := a.InvokeCall(CallInfo{LeaseID: leaseID, DispatchID: "dispatch-unresponsive", LeaseDir: t.TempDir()}, "instructions", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	cleaned := make(chan error, 1)
	go func() { cleaned <- a.CleanupSessionContext(ctx, leaseID, resourceName) }()
	select {
	case err := <-cleaned:
		if err != nil {
			t.Fatalf("cleanup of a worker that ignores stdin EOF: %v", err)
		}
	case <-time.After(15 * time.Second):
		// 卡住的是被测代码：先杀掉假上游收尸，否则整个包测试挂死。
		a.mu.Lock()
		s := a.sessions[leaseID]
		delete(a.sessions, leaseID)
		a.mu.Unlock()
		if s != nil && s.worker != nil {
			_ = s.worker.cmd.Process.Kill()
		}
		<-cleaned
		t.Fatal("CleanupSession blocked on a worker that ignores stdin EOF")
	}
	a.mu.Lock()
	_, kept := a.sessions[leaseID]
	a.mu.Unlock()
	if kept {
		t.Fatal("session survived a successful cleanup")
	}
}
