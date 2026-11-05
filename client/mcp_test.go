package client

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"testing"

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
