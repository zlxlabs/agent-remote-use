package client

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

var mcpCLIOnlyOps = map[string]bool{
	"mcp":                true,
	"lease.get":          true,
	"admin.token.create": true,
	"admin.token.list":   true,
	"admin.token.revoke": true,
	"admin.device.add":   true,
	"admin.lease.revoke": true,
	"admin.device.clear": true,
}

func TestMCPToolsMatchOpsTable(t *testing.T) {
	allowed := map[string]bool{}
	for _, n := range mcpAgentTools {
		if allowed[n] {
			t.Fatalf("duplicate fixed tool %s", n)
		}
		allowed[n] = true
	}
	if len(mcpAgentTools) != 13 {
		t.Fatalf("fixed tool table=%d want=13", len(mcpAgentTools))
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
			if tool.InputSchema["type"] != "object" {
				t.Fatalf("tool %s schema type=%v", name, tool.InputSchema["type"])
			}
			props, _ := tool.InputSchema["properties"].(map[string]any)
			if len(props) != len(op.Params) {
				t.Fatalf("tool %s properties=%d params=%d", name, len(props), len(op.Params))
			}
		}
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
				"arguments": map[string]any{},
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

// MCP device_exec 长调用：wait=false 发起后立即返回 call_id；60 秒续期循环
// （测试用短间隔驱动）在调用 RUNNING 期间持续续租，终态后停止。
// 改坏 deviceExecMCP 的请求组装或 renewLoopWith 的停/续逻辑会红。
func TestMCPDeviceExecLongCallRenewsLease(t *testing.T) {
	var renewCount int32
	var mu sync.Mutex
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/calls", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var req struct {
			Params struct {
				Argv []string `json:"argv"`
			} `json:"params"`
			Wait  bool   `json:"wait"`
			Lease string `json:"lease_id"`
		}
		if err := json.Unmarshal(b, &req); err != nil {
			t.Errorf("call body: %v", err)
		}
		if req.Wait || req.Lease != "L9" || len(req.Params.Argv) != 3 {
			t.Errorf("unexpected call body: %s", b)
		}
		w.Write([]byte(`{"call_id":"c_long","status":"RUNNING"}`))
	})
	mux.HandleFunc("GET /v1/calls/c_long", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		n := renewCount
		mu.Unlock()
		// 第二轮续租后变终态，循环应停止（renewCount 停在 2）。
		status := "RUNNING"
		if n >= 2 {
			status = "SUCCEEDED"
		}
		w.Write([]byte(`{"status":"` + status + `"}`))
	})
	mux.HandleFunc("POST /v1/leases/renew", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(b), "L9") {
			t.Errorf("renew body: %s", b)
		}
		mu.Lock()
		renewCount++
		mu.Unlock()
		w.Write([]byte(`{}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	env := &Env{Gateway: srv.URL, Token: "t"}
	result, re := callTool(env, mustJSON(t, map[string]any{
		"name": "device_exec",
		"arguments": map[string]any{
			"lease": "L9",
			"argv":  []string{"sh", "-c", "echo hi"},
		},
	}))
	if re != nil {
		t.Fatalf("rpc error: %+v", re)
	}
	if !strings.Contains(result.Content[0].Text, `"call_id":"c_long"`) {
		t.Fatalf("device_exec did not return call id: %s", result.Content[0].Text)
	}
	renewLoopWith(env, "L9", "c_long", 20*time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if renewCount != 2 {
		t.Fatalf("renew count=%d want exactly 2 (stops at terminal status)", renewCount)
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

// device_call 的 params JSON 经 MCP 类型处理后仍保留 upload.files 数组。
func TestMCPDeviceCallPreservesUploadFilesArray(t *testing.T) {
	var received struct {
		Params struct {
			Selector string   `json:"selector"`
			Files    []string `json:"files"`
		} `json:"params"`
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/calls" {
			t.Errorf("request %s %s", r.Method, r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&received); err != nil {
			t.Errorf("decode actual gateway request: %v", err)
		}
		_, _ = w.Write([]byte(`{"call_id":"c_mcp_upload","status":"SUCCEEDED"}`))
	}))
	defer srv.Close()

	_, rpcErr := callTool(&Env{Gateway: srv.URL, Token: "agent"}, mustJSON(t, map[string]any{
		"name": "device_call",
		"arguments": map[string]any{
			"lease": "L1", "resource": "browser:work", "tool": "upload",
			"params": map[string]any{
				"selector": "#files",
				"files":    []string{"aru-file:f_one", "aru-file:f_two"},
			},
		},
	}))
	if rpcErr != nil {
		t.Fatalf("MCP call error: %+v", rpcErr)
	}
	if received.Params.Selector != "#files" || len(received.Params.Files) != 2 || received.Params.Files[0] != "aru-file:f_one" || received.Params.Files[1] != "aru-file:f_two" {
		t.Fatalf("actual gateway params=%+v; upload files array changed or was dropped", received.Params)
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
