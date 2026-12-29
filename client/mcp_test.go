package client

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

var mcpCLIOnlyOps = map[string]bool{
	"mcp":                    true,
	"lease.get":              true,
	"lease.clear_quarantine": true,
	"admin.token.create":     true,
	"admin.token.list":       true,
	"admin.token.grant":      true,
	"admin.token.revoke":     true,
	"admin.audit.list":       true,
	"admin.pairing.create":   true,
	"admin.pairing.list":     true,
	"admin.pairing.approve":  true,
	"admin.pairing.reject":   true,
	"admin.device.add":       true,
	"admin.lease.revoke":     true,
	"admin.device.clear":     true,
	"admin.device.disable":   true,
	"admin.device.enable":    true,
	"admin.device.retoken":   true,
	"admin.device.remove":    true,
	"admin.alert.test":       true,
}

func TestMCPToolsMatchOpsTable(t *testing.T) {
	allowed := map[string]bool{}
	for _, n := range mcpAgentTools {
		if allowed[n] {
			t.Fatalf("duplicate fixed tool %s", n)
		}
		allowed[n] = true
	}
	if len(mcpAgentTools) != 15 {
		t.Fatalf("fixed tool table=%d want=15", len(mcpAgentTools))
	}
	tools := mcpTools()
	have := map[string]mcpTool{}
	for _, tool := range tools {
		if !allowed[tool.Name] {
			t.Fatalf("exposed tool %s not in Agent 入口 table", tool.Name)
		}
		if strings.HasPrefix(tool.Name, "admin_") {
			t.Fatalf("tools/list contains admin tool %s", tool.Name)
		}
		have[tool.Name] = tool
	}
	if _, ok := have["device_call"]; !ok {
		t.Fatal("missing device_call")
	}
	for _, op := range Table() {
		name := mcpToolName(op)
		inFixed := allowed[name]
		inCLI := mcpCLIOnlyOps[op.Name]
		switch {
		case inFixed && inCLI:
			t.Fatalf("op %s in both Agent 入口 table and CLI-only list", op.Name)
		case !inFixed && !inCLI:
			t.Fatalf("op %s maps to %s, not in Agent 入口 table or CLI-only list", op.Name, name)
		case inCLI:
			if _, ok := have[name]; ok {
				t.Fatalf("CLI-only op %s exposed as %s", op.Name, name)
			}
		default:
			tool, ok := have[name]
			if !ok {
				t.Fatalf("op %s missing mcp tool %s", op.Name, name)
			}
			if strings.TrimSpace(op.Summary) == "" || tool.Description != op.Summary {
				t.Fatalf("tool %s description=%q want op.Summary %q", name, tool.Description, op.Summary)
			}
			if tool.InputSchema["type"] != "object" {
				t.Fatalf("tool %s schema type=%v", name, tool.InputSchema["type"])
			}
			props, _ := tool.InputSchema["properties"].(map[string]any)
			wantProperties := len(op.Params)
			if op.Positional != "" {
				wantProperties++
			}
			if op.Name == "file.get" {
				wantProperties-- // MCP file_get uses inline/temporary output, not CLI --out.
			}
			if op.Name == "fs.pull" {
				wantProperties-- // MCP fs_pull decides the destination itself, not CLI --out.
			}
			if op.Name == "status" {
				wantProperties -= 2 // --json and --watch are CLI-only presentation flags.
				for _, name := range []string{"json", "watch"} {
					if _, ok := props[name]; ok {
						t.Errorf("device_status exposes CLI-only input %q", name)
					}
				}
			}
			if len(props) != wantProperties {
				t.Fatalf("tool %s properties=%d want=%d", name, len(props), wantProperties)
			}
			if _, hasLease := props["lease"]; hasLease {
				for _, req := range requiredStrings(tool.InputSchema["required"]) {
					if req == "lease" {
						t.Fatalf("tool %s lists lease as required", name)
					}
				}
			}
		}
	}
}

func requiredStrings(raw any) []string {
	switch v := raw.(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			s, ok := item.(string)
			if !ok {
				continue
			}
			out = append(out, s)
		}
		return out
	default:
		return nil
	}
}

func serveMsgs(t *testing.T, env *Env, msgs ...any) []map[string]json.RawMessage {
	t.Helper()
	var in bytes.Buffer
	enc := json.NewEncoder(&in)
	for _, m := range msgs {
		if err := enc.Encode(m); err != nil {
			t.Fatal(err)
		}
	}
	if env == nil {
		env = &Env{Stderr: io.Discard}
	}
	var out bytes.Buffer
	if err := ServeMCP(&in, &out, env); err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(&out)
	var resps []map[string]json.RawMessage
	for {
		var m map[string]json.RawMessage
		if err := dec.Decode(&m); err != nil {
			if err == io.EOF {
				break
			}
			t.Fatal(err, out.String())
		}
		resps = append(resps, m)
	}
	return resps
}

func initReq(id int) map[string]any {
	return map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": mcpProtocolVersion,
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "test", "version": "0"},
		},
	}
}

func TestMCPPositionalSchemaAndCoercion(t *testing.T) {
	t.Setenv("ARU_LEASE", "")
	op := Op{Name: "evidence", Positional: "lease", Params: []Param{{Name: "out", Required: true, Schema: "string"}}}
	schema := mcpInputSchema(op)
	props := schema["properties"].(map[string]any)
	required := requiredStrings(schema["required"])
	if _, ok := props["lease"]; !ok {
		t.Fatalf("positional schema missing lease properties=%v", props)
	}
	if len(required) != 1 || required[0] != "out" {
		t.Fatalf("lease must be optional in MCP schema, required=%v", required)
	}
	args, re := coerceArgs(op, json.RawMessage(`{"lease":"L-pos","out":"/tmp/evidence"}`))
	if re != nil || args["lease"] != "L-pos" {
		t.Fatalf("positional lease args=%v error=%v", args, re)
	}
	_, re = coerceArgs(op, json.RawMessage(`{"out":"/tmp/evidence"}`))
	if re == nil || !strings.Contains(re.Message, "missing lease") {
		t.Fatalf("missing lease without memory or ARU_LEASE want error, got %+v", re)
	}
	t.Setenv("ARU_LEASE", "L-env")
	required = requiredStrings(mcpInputSchema(op)["required"])
	if len(required) != 1 || required[0] != "out" {
		t.Fatalf("ARU_LEASE positional required=%v", required)
	}
	args, re = coerceArgs(op, json.RawMessage(`{"out":"/tmp/evidence"}`))
	if re != nil || args["lease"] != "L-env" {
		t.Fatalf("ARU_LEASE positional args=%v error=%v", args, re)
	}
}

func TestServeMCPInitializeAndList(t *testing.T) {
	resps := serveMsgs(t, nil,
		initReq(1),
		map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"},
		map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list"},
	)
	if len(resps) != 2 {
		t.Fatalf("responses=%d body=%v", len(resps), resps)
	}
	var initOut struct {
		Result struct {
			ProtocolVersion string `json:"protocolVersion"`
			ServerInfo      struct {
				Name string `json:"name"`
			} `json:"serverInfo"`
		} `json:"result"`
	}
	if err := json.Unmarshal(mustMarshal(t, resps[0]), &initOut); err != nil {
		t.Fatal(err)
	}
	if initOut.Result.ProtocolVersion != mcpProtocolVersion || initOut.Result.ServerInfo.Name != "aru" {
		t.Fatalf("initialize=%+v", initOut.Result)
	}
	var list struct {
		Result struct {
			Tools []mcpTool `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(mustMarshal(t, resps[1]), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Result.Tools) != len(mcpTools()) {
		t.Fatalf("listed=%d want=%d", len(list.Result.Tools), len(mcpTools()))
	}
	names := map[string]bool{}
	for _, tool := range list.Result.Tools {
		names[tool.Name] = true
	}
	for _, name := range mcpAgentTools {
		if !names[name] {
			t.Fatalf("fixed tool %s absent from actual tools/list", name)
		}
	}
	if !names["device_call"] || !names["lease_acquire"] || !names["lease_release"] {
		t.Fatalf("tools=%v", names)
	}
	for name := range names {
		if strings.HasPrefix(name, "admin_") {
			t.Fatalf("tools/list contains admin tool %s", name)
		}
	}
}

func TestServeMCPInvalidParams(t *testing.T) {
	resps := serveMsgs(t, nil,
		initReq(1),
		map[string]any{
			"jsonrpc": "2.0",
			"id":      2,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "lease_acquire",
				"arguments": map[string]any{"holder": "sess-a"},
			},
		},
		map[string]any{
			"jsonrpc": "2.0",
			"id":      3,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "device_call",
				"arguments": map[string]any{"lease": "l_1", "resource": "echo", "tool": "echo", "unknown": "x"},
			},
		},
		map[string]any{
			"jsonrpc": "2.0",
			"id":      4,
			"method":  "tools/call",
			"params":  map[string]any{"name": "admin_token_create"},
		},
	)
	if len(resps) != 4 {
		t.Fatalf("responses=%d", len(resps))
	}
	// resp2：lease_acquire 空参数 —— device/platform/tag 三选一后，
	// 校验移入操作 Run，错误以 isError tool result 返回（非 JSON-RPC error）。
	var resp2 struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal(mustMarshal(t, resps[1]), &resp2); err != nil {
		t.Fatal(err)
	}
	if !resp2.Result.IsError || len(resp2.Result.Content) == 0 || !strings.Contains(resp2.Result.Content[0].Text, proto.BAD_REQUEST) {
		t.Fatalf("resp 2: want isError tool result with BAD_REQUEST, got %s", mustMarshal(t, resps[1]))
	}
	for i, resp := range resps[2:] {
		var parsed struct {
			Error *struct {
				Code    int         `json:"code"`
				Message string      `json:"message"`
				Data    proto.Error `json:"data"`
			} `json:"error"`
		}
		if err := json.Unmarshal(mustMarshal(t, resp), &parsed); err != nil {
			t.Fatal(err)
		}
		if parsed.Error == nil {
			t.Fatalf("resp %d: expected error, got %s", i+2, mustMarshal(t, resp))
		}
		if parsed.Error.Code != -32602 {
			t.Fatalf("resp %d code=%d", i+2, parsed.Error.Code)
		}
		if parsed.Error.Data.Code != proto.MCP_INVALID_PARAMS {
			t.Fatalf("resp %d data.code=%s want=%s body=%s", i+2, parsed.Error.Data.Code, proto.MCP_INVALID_PARAMS, mustMarshal(t, resp))
		}
		if !strings.Contains(parsed.Error.Message, proto.MCP_INVALID_PARAMS) {
			t.Fatalf("resp %d message=%s", i+2, parsed.Error.Message)
		}
	}
}

func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Exec keeps its asynchronous contract, but even the first POST uses the MCP deadline.
func TestMCPDeviceExecSubmitsOnceWithinBudget(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		t.Run(fmt.Sprintf("blocked=%t", blocked), func(t *testing.T) {
			var postCount atomic.Int32
			posted := make(chan string, 1)
			canceled := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/v1/calls" || postCount.Add(1) != 1 {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				var req struct {
					CallID string `json:"call_id"`
					Params struct {
						Argv []string `json:"argv"`
					} `json:"params"`
					Wait  *bool  `json:"wait"`
					Lease string `json:"lease_id"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.CallID == "" ||
					req.Wait == nil || *req.Wait || req.Lease != "L9" || strings.Join(req.Params.Argv, " ") != "sh -c echo hi" || r.URL.Query().Get("wait_ms") != "0" {
					t.Errorf("bad async POST payload: %+v query=%s err=%v", req, r.URL.RawQuery, err)
				}
				posted <- req.CallID
				if blocked {
					<-r.Context().Done()
					close(canceled)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"call_id": req.CallID, "status": proto.CallRunning})
			}))
			defer srv.Close()

			const budget = 150 * time.Millisecond
			start := time.Now()
			result, re := callToolWithClock(&Env{Gateway: srv.URL, Token: "t"}, mustJSON(t, map[string]any{
				"name": "device_exec", "arguments": map[string]any{"lease": "L9", "argv": []string{"sh", "-c", "echo hi"}},
			}), nil, budget, time.Now)
			if re != nil || result.IsError || len(result.Content) != 1 || time.Since(start) > budget+500*time.Millisecond {
				t.Fatalf("exec did not return within budget: result=%+v rpc=%+v", result, re)
			}
			var produced string
			select {
			case produced = <-posted:
			default:
				t.Fatal("no POST reached gateway")
			}
			want := proto.CallRunning
			if blocked {
				want = proto.CallUnknown
				select {
				case <-canceled:
				case <-time.After(time.Second):
					t.Fatal("exec deadline did not cancel POST")
				}
			}
			var out map[string]any
			if err := json.Unmarshal([]byte(result.Content[0].Text), &out); err != nil || out["call_id"] != produced || out["status"] != want || postCount.Load() != 1 {
				t.Fatalf("result=%+v POSTs=%d err=%v", out, postCount.Load(), err)
			}
		})
	}
}

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// device_call 的 MCP producer 请求体仍保留 upload.files 数组。
func TestMCPFileGetIgnoresUntrustedName(t *testing.T) {
	payload := []byte("not an image")
	sum := sha256.Sum256(payload)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-ARU-File-Name", "../../escape.bin")
		w.Header().Set("X-ARU-SHA256", hex.EncodeToString(sum[:]))
		w.Header().Set("X-ARU-Size", strconv.Itoa(len(payload)))
		w.Write(payload)
	}))
	defer srv.Close()
	result, _ := fileGetMCP(&Env{Gateway: srv.URL, Token: "agent"}, "f_test", "L-1", time.Now().Add(time.Minute))
	path := result.Content[0].Text
	if result.Content[0].Type != "text" || !filepath.IsAbs(path) || filepath.Base(path) != "file-f_test" || !strings.HasPrefix(filepath.Base(filepath.Dir(path)), "aru-file-") {
		t.Fatalf("unsafe downloaded path: %+v", result)
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("saved bytes=%q err=%v", got, err)
	}
	if err := os.RemoveAll(filepath.Dir(path)); err != nil {
		t.Fatal(err)
	}
}

func TestMCPFileGetBadBytesHashMismatch(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	good := []byte("\x89PNG\r\n\x1a\nABCD")
	bad := []byte("\x89PNG\r\n\x1a\nWXYZ")
	sum := sha256.Sum256(good)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-ARU-SHA256", hex.EncodeToString(sum[:]))
		w.Header().Set("X-ARU-Size", strconv.Itoa(len(bad)))
		_, _ = w.Write(bad)
	}))
	defer srv.Close()
	resps := serveMsgs(t, &Env{Gateway: srv.URL, Token: "agent", Stderr: io.Discard},
		initReq(1),
		map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call",
			"params": map[string]any{"name": "file_get", "arguments": map[string]any{"id": "f_bad", "lease": "L-1"}}},
	)
	if len(resps) != 2 {
		t.Fatalf("responses=%d", len(resps))
	}
	raw := mustMarshal(t, resps[1])
	if !bytes.Contains(raw, []byte(`"isError":true`)) || !bytes.Contains(raw, []byte(proto.FILE_HASH_MISMATCH)) || bytes.Contains(raw, []byte(`"type":"image"`)) {
		t.Fatalf("want isError FILE_HASH_MISMATCH without image, got %s", raw)
	}
	entries, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("leftover temp files: %v", entries)
	}
}

func TestMCPDeviceCallPreservesUploadFilesArray(t *testing.T) {
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		_, _ = w.Write([]byte(`{"call_id":"c_mcp_upload","status":"SUCCEEDED"}`))
	}))
	defer srv.Close()
	_, rpcErr := callTool(&Env{Gateway: srv.URL, Token: "agent"}, mustJSON(t, map[string]any{
		"name": "device_call", "arguments": map[string]any{"lease": "L1", "resource": "browser:webbridge:work", "tool": "upload",
			"params": map[string]any{"selector": "#files", "files": []string{"aru-file:f_one", "aru-file:f_two"}}},
	}), nil)
	if rpcErr != nil || !bytes.Contains(body, []byte(`"files":["aru-file:f_one","aru-file:f_two"]`)) || !bytes.Contains(body, []byte(`"selector":"#files"`)) {
		t.Fatalf("MCP actual gateway request=%s error=%v", body, rpcErr)
	}
}

// 省略可选参数不产生空串键（PR #4 收口）；bool 参数接受 boolean。
// 改坏 coerceArgs 的省略语义或 coerceParam 的类型闸会红。
func TestMCPCoerceArgsOmittedParamsNotPrefilled(t *testing.T) {
	op := Op{Name: "t", Use: "t", Params: []Param{
		{Name: "lease", Flag: "lease", Required: true, Schema: "string"},
		{Name: "ttl", Flag: "ttl", Schema: "string"},
		{Name: "flag", Flag: "flag", Schema: "bool"},
		{Name: "data", Flag: "data", Schema: "json"},
	}}
	t.Setenv("ARU_LEASE", "env-lease")
	args, re := coerceArgs(op, mustJSON(t, map[string]any{
		"flag": true,
		"data": map[string]any{"k": "v"},
	}))
	if re != nil {
		t.Fatalf("rpc error: %+v", re)
	}
	if _, ok := args["ttl"]; ok {
		t.Fatalf("omitted optional param present: %v", args)
	}
	if args["lease"] != "env-lease" {
		t.Fatalf("ARU_LEASE default lost: %v", args)
	}
	if args["flag"] != "1" {
		t.Fatalf("bool true not coerced: %v", args)
	}
	if !strings.HasPrefix(args["data"], "{") {
		t.Fatalf("json param not object: %v", args)
	}
	// 声明 object 的参数拒绝数组等其他 JSON 类型（声明与接受一致）。
	if _, re := coerceParam(Param{Name: "data", Schema: "json"}, json.RawMessage(`[1]`)); re == nil {
		t.Fatal("json schema accepted an array")
	}
	// array schema 拒绝非数组。
	if _, re := coerceParam(Param{Name: "argv", Schema: "array"}, json.RawMessage(`{"a":1}`)); re == nil {
		t.Fatal("array schema accepted an object")
	}
}

func mcpToolCall(id int, name string, args map[string]any) map[string]any {
	return map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  "tools/call",
		"params":  map[string]any{"name": name, "arguments": args},
	}
}

func mcpCallArgs(callID string, extra map[string]any) map[string]any {
	args := map[string]any{
		"resource": "echo",
		"tool":     "echo",
		"params":   map[string]any{"message": "hi"},
		"call_id":  callID,
	}
	for k, v := range extra {
		args[k] = v
	}
	return args
}

func mcpResultText(t *testing.T, resp map[string]json.RawMessage) string {
	t.Helper()
	var result struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(resp["result"], &result); err != nil {
		t.Fatalf("result=%s: %v", resp["result"], err)
	}
	if result.IsError {
		t.Fatalf("tool isError text=%v", result.Content)
	}
	if len(result.Content) == 0 {
		t.Fatal("empty tool content")
	}
	return result.Content[0].Text
}

func mcpRPCErrorMessage(t *testing.T, resp map[string]json.RawMessage) string {
	t.Helper()
	var parsed struct {
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(mustMarshal(t, resp), &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.Error == nil {
		t.Fatalf("expected rpc error, got %s", mustMarshal(t, resp))
	}
	return parsed.Error.Message
}

// 进程内记住最近一次成功 lease_acquire；省略 lease 时按
// 显式参数 > 记忆 > ARU_LEASE 填。改坏 callTool 的记忆/清除或
// coerceArgsWithMem 的优先级会红。
func TestMCPRememberedLeaseBeatsEnv(t *testing.T) {
	t.Setenv("ARU_LEASE", "env-lease")
	var gotLease string
	mux := http.NewServeMux()
	var acquireLeaseID string
	mux.HandleFunc("POST /v1/leases", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var req map[string]any
		if err := json.Unmarshal(b, &req); err != nil {
			t.Errorf("acquire body=%s: %v", b, err)
		}
		// #494：请求必须带前置句柄字段（跨发布边界：客户端实际发出的 payload）。
		id, _ := req["lease_id"].(string)
		if id == "" || req["holder_key_hash"] == "" {
			t.Errorf("acquire body missing lease_id/holder_key_hash: %s", b)
		}
		acquireLeaseID = id
		// 网关响应不含 lease 句柄（#494），客户端本地填入前置句柄。
		_, _ = w.Write([]byte(`{"lease_id":"` + id + `","resources":["echo"]}`))
	})
	mux.HandleFunc("POST /v1/calls", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var req struct {
			LeaseID string `json:"lease_id"`
		}
		if err := json.Unmarshal(b, &req); err != nil {
			t.Errorf("call body=%s: %v", b, err)
		}
		gotLease = req.LeaseID
		_, _ = w.Write([]byte(`{"call_id":"c_env","status":"SUCCEEDED"}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	serveMsgs(t, &Env{Gateway: srv.URL, Token: "agent", Stderr: io.Discard},
		initReq(1),
		map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"},
		mcpToolCall(2, "lease_acquire", map[string]any{"device": "mac1", "holder": "sess-a", "resource": "echo"}),
		mcpToolCall(3, "device_call", mcpCallArgs("c_env", nil)),
	)
	if gotLease == "" || !strings.HasPrefix(gotLease, acquireLeaseID+".") {
		t.Fatalf("omitted lease filled %q want remembered handle (prefix %s) over ARU_LEASE env", gotLease, acquireLeaseID)
	}
}

func TestMCPRememberedLease(t *testing.T) {
	var mu sync.Mutex
	var acquireN int
	var callLeaseIDs []string
	var acquireLeaseID string
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/leases", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var req map[string]any
		if err := json.Unmarshal(b, &req); err != nil {
			t.Errorf("acquire body=%s: %v", b, err)
		}
		mu.Lock()
		acquireN++
		n := acquireN
		// #494：请求必须带前置句柄字段（跨发布边界：客户端实际发出的 payload）。
		id, _ := req["lease_id"].(string)
		ok := id != "" && req["holder_key_hash"] != ""
		mu.Unlock()
		if !ok {
			t.Errorf("acquire body missing lease_id/holder_key_hash: %s", b)
		}
		if n >= 2 {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"code":"BUSY","message":"busy"}`))
			return
		}
		mu.Lock()
		acquireLeaseID = id
		mu.Unlock()
		// 网关响应不含 lease 句柄（#494），客户端本地填入前置句柄。
		_, _ = w.Write([]byte(`{"lease_id":"` + id + `","resources":["echo"]}`))
	})
	mux.HandleFunc("POST /v1/leases/release", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		want := acquireLeaseID + "."
		mu.Unlock()
		if !bytes.Contains(b, []byte(`"lease_id":"`+want)) {
			t.Errorf("release body=%s want remembered handle prefix %s", b, want)
		}
		_, _ = w.Write([]byte(`{"released":true}`))
	})
	mux.HandleFunc("POST /v1/calls", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var req struct {
			LeaseID string `json:"lease_id"`
			CallID  string `json:"call_id"`
		}
		if err := json.Unmarshal(b, &req); err != nil {
			t.Errorf("call body=%s: %v", b, err)
		}
		mu.Lock()
		callLeaseIDs = append(callLeaseIDs, req.LeaseID)
		mu.Unlock()
		_, _ = w.Write([]byte(`{"call_id":"` + req.CallID + `","status":"SUCCEEDED"}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	env := &Env{Gateway: srv.URL, Token: "agent", Stderr: io.Discard}
	resps := serveMsgs(t, env,
		initReq(1),
		map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"},
		mcpToolCall(2, "lease_acquire", map[string]any{"device": "mac1", "holder": "sess-a", "resource": "echo"}),
		mcpToolCall(3, "device_call", mcpCallArgs("c_omit", nil)),
		mcpToolCall(4, "device_call", mcpCallArgs("c_explicit", map[string]any{"lease": "L-other.s"})),
		mcpToolCall(5, "lease_acquire", map[string]any{"device": "mac1", "holder": "sess-a", "resource": "echo"}),
		mcpToolCall(6, "device_call", mcpCallArgs("c_after_fail", nil)),
		mcpToolCall(7, "lease_release", map[string]any{"resource": "echo"}),
		mcpToolCall(8, "device_call", mcpCallArgs("c_after_partial", nil)),
		mcpToolCall(9, "lease_release", map[string]any{}),
		mcpToolCall(10, "device_call", mcpCallArgs("c_after_full", nil)),
	)
	if len(resps) != 10 {
		t.Fatalf("responses=%d", len(resps))
	}
	if got := mcpResultText(t, resps[1]); !strings.Contains(got, `"lease_id":"`+func() string { mu.Lock(); defer mu.Unlock(); return acquireLeaseID }()+`"`) {
		t.Fatalf("acquire=%s", got)
	}
	var failAcquire struct {
		Result struct {
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal(mustMarshal(t, resps[4]), &failAcquire); err != nil || !failAcquire.Result.IsError {
		t.Fatalf("second acquire want isError, got %s", mustMarshal(t, resps[4]))
	}
	if msg := mcpRPCErrorMessage(t, resps[9]); !strings.Contains(msg, "missing lease") {
		t.Fatalf("after full release want missing lease, got %s", msg)
	}

	mu.Lock()
	got := append([]string(nil), callLeaseIDs...)
	mu.Unlock()
	mu.Lock()
	handlePrefix := acquireLeaseID + "."
	mu.Unlock()
	want := []func(string) bool{
		func(s string) bool { return strings.HasPrefix(s, handlePrefix) },
		func(s string) bool { return s == "L-other.s" },
		func(s string) bool { return strings.HasPrefix(s, handlePrefix) },
		func(s string) bool { return strings.HasPrefix(s, handlePrefix) },
	}
	if len(got) != len(want) {
		t.Fatalf("gateway lease_ids=%v want=%d calls matching remembered handle/explicit", got, len(want))
	}
	for i, match := range want {
		if !match(got[i]) {
			t.Fatalf("gateway lease_ids=%v: call %d must be remembered handle (prefix %s) or explicit", got, i, handlePrefix)
		}
	}
}

// TestMCPEnvFromResolveConnCarriesConfigToken 锁「MCP 入口走同一解析」的
// 单测一半：MCP 工具调用的 Env 由 resolveConn 产出（CLI 的 RunCLI 与
// aru mcp op 共用该函数），网关侧收到的 Authorization 是 config.json
// token_file 里的令牌；端到端形状由 cmd/aru/config_e2e_test.go 补。
func TestMCPEnvFromResolveConnCarriesConfigToken(t *testing.T) {
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		w.Write([]byte(`{"devices":[]}`))
	}))
	defer srv.Close()

	token := "tok-from-config-mcp"
	cfgJSON := `{"gateway":"` + srv.URL + `","token_file":"agent.token"}`
	dir := filepath.Join(t.TempDir(), "aru")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "agent.token"), []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", filepath.Dir(dir))

	gw, tok, pin, err := resolveConn("", "", "")
	if err != nil {
		t.Fatal(err)
	}
	env := &Env{Gateway: gw, Token: tok, Pin: pin, Stdout: io.Discard, Stderr: io.Discard}
	result, re := callTool(env, mustJSON(t, map[string]any{
		"name":      "device_status",
		"arguments": map[string]any{},
	}), nil)
	if re != nil {
		t.Fatalf("rpc error: %+v", re)
	}
	if result.IsError {
		t.Fatalf("device_status isError: %s", result.Content)
	}
	if auth != "Bearer "+token {
		t.Fatalf("gateway saw Authorization %q, want Bearer token from config token_file", auth)
	}
}

func TestMCPQueuedCancellation(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			CallID string `json:"call_id"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		mu.Lock()
		calls = append(calls, body.CallID)
		mu.Unlock()
		if body.CallID == "c_first" {
			close(started)
			<-release
		}
		_, _ = w.Write([]byte(`{"call_id":"` + body.CallID + `","status":"SUCCEEDED"}`))
	}))
	defer srv.Close()
	in, writer := io.Pipe()
	var out bytes.Buffer
	done := make(chan error, 1)
	go func() { done <- ServeMCP(in, &out, &Env{Gateway: srv.URL, Token: "agent", Stderr: io.Discard}) }()
	enc := json.NewEncoder(writer)
	if err := enc.Encode(initReq(1)); err != nil {
		t.Fatal(err)
	}
	if err := enc.Encode(mcpToolCall(2, "device_call", mcpCallArgs("c_first", map[string]any{"lease": "L1"}))); err != nil {
		t.Fatal(err)
	}
	<-started
	readAhead := make(chan error, 1)
	go func() {
		for _, msg := range []any{
			mcpToolCall(3, "device_call", mcpCallArgs("c_cancelled", map[string]any{"lease": "L1"})),
			map[string]any{"jsonrpc": "2.0", "method": "notifications/cancelled", "params": map[string]any{"requestId": 3}},
			mcpToolCall(4, "device_call", mcpCallArgs("c_after", map[string]any{"lease": "L1"})),
		} {
			if err := enc.Encode(msg); err != nil {
				readAhead <- err
				return
			}
		}
		readAhead <- writer.Close()
	}()
	var readErr error
	select {
	case readErr = <-readAhead:
	case <-time.After(2 * time.Second):
		readErr = errors.New("input was not read while first call was blocked")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if readErr != nil {
		t.Fatal(readErr)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(calls, ",") != "c_first,c_after" {
		t.Fatalf("gateway calls=%v", calls)
	}
	dec := json.NewDecoder(&out)
	var ids []string
	for {
		var resp struct {
			ID json.RawMessage `json:"id"`
		}
		if err := dec.Decode(&resp); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, string(resp.ID))
	}
	if strings.Join(ids, ",") != "1,2,4" {
		t.Fatalf("response ids=%v", ids)
	}
	t.Run("queued budget and dispatched cancellation", testMCPQueuedBudget)
}

func testMCPQueuedBudget(t *testing.T) {
	for _, tc := range []struct {
		name        string
		elapsed     time.Duration
		wantExpired bool
	}{
		{"expired", 46 * time.Second, true},
		{"remaining", 30 * time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started := make(chan struct{})
			release := make(chan struct{})
			var mu sync.Mutex
			var bodies []map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
					return
				}
				mu.Lock()
				bodies = append(bodies, body)
				mu.Unlock()
				if r.URL.Path == "/v1/calls" {
					close(started)
					<-release
					_, _ = w.Write([]byte(`{"call_id":"c_first","status":"SUCCEEDED"}`))
				} else {
					_, _ = w.Write([]byte(`{"lease_id":"` + body["lease_id"].(string) + `","resources":["echo"]}`))
				}
			}))
			defer srv.Close()
			base := time.Now()
			var elapsed atomic.Int64
			now := func() time.Time { return base.Add(time.Duration(elapsed.Load())) }
			in, writer := io.Pipe()
			var out bytes.Buffer
			done := make(chan error, 1)
			go func() {
				done <- serveMCPWithClock(in, &out, &Env{Gateway: srv.URL, Token: "agent", Stderr: io.Discard}, now)
			}()
			enc := json.NewEncoder(writer)
			if err := enc.Encode(initReq(1)); err != nil {
				t.Fatal(err)
			}
			if err := enc.Encode(mcpToolCall(2, "device_call", mcpCallArgs("c_first", map[string]any{"lease": "L1"}))); err != nil {
				t.Fatal(err)
			}
			<-started
			readAhead := make(chan error, 1)
			go func() {
				for _, msg := range []any{
					map[string]any{"jsonrpc": "2.0", "method": "notifications/cancelled", "params": map[string]any{"requestId": 2}},
					mcpToolCall(3, "lease_acquire", map[string]any{"device": "mac1", "holder": "sess-a", "resource": "echo", "wait": "90s"}),
					map[string]any{"jsonrpc": "2.0", "id": 4, "method": "tools/list"},
				} {
					if err := enc.Encode(msg); err != nil {
						readAhead <- err
						return
					}
				}
				readAhead <- writer.Close()
			}()
			if err := <-readAhead; err != nil {
				t.Fatal(err)
			}
			elapsed.Store(int64(tc.elapsed))
			close(release)
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			defer mu.Unlock()
			wantCalls := 2
			if tc.wantExpired {
				wantCalls = 1
			}
			if len(bodies) != wantCalls {
				t.Fatalf("gateway payloads=%v want %d", bodies, wantCalls)
			}
			if !tc.wantExpired && bodies[1]["wait_seconds"] != float64(10) {
				t.Fatalf("remaining queue budget not applied: %v", bodies[1])
			}
			dec := json.NewDecoder(&out)
			var responses []map[string]json.RawMessage
			for {
				var resp map[string]json.RawMessage
				if err := dec.Decode(&resp); err == io.EOF {
					break
				} else if err != nil {
					t.Fatal(err)
				}
				responses = append(responses, resp)
			}
			if len(responses) != 4 || string(responses[1]["id"]) != "2" || string(responses[2]["id"]) != "3" || string(responses[3]["id"]) != "4" {
				t.Fatalf("responses=%v", responses)
			}
			if strings.Contains(string(responses[2]["result"]), "mcp-request-expired-before-dispatch") != tc.wantExpired {
				t.Fatalf("second result=%s", responses[2]["result"])
			}
			if tc.wantExpired && !strings.Contains(string(responses[2]["result"]), `"isError":true`) {
				t.Fatalf("second result=%s", responses[2]["result"])
			}
			if tc.wantExpired && (!strings.Contains(string(responses[2]["result"]), "not dispatched") || !strings.Contains(string(responses[2]["result"]), "safe to initiate again")) {
				t.Fatalf("expired result does not explain safe re-initiation: %s", responses[2]["result"])
			}
			if !strings.Contains(mcpResultText(t, responses[1]), `"call_id":"c_first"`) {
				t.Fatalf("dispatched call response=%s", responses[1]["result"])
			}
		})
	}
}
