package client

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestMCPToolsMatchOpsTable(t *testing.T) {
	ops := mcpOps()
	tools := mcpTools()
	if len(tools) != len(ops) {
		t.Fatalf("mcp tools=%d ops=%d", len(tools), len(ops))
	}
	byName := map[string]mcpTool{}
	for _, tool := range tools {
		if _, dup := byName[tool.Name]; dup {
			t.Fatalf("duplicate mcp tool %s", tool.Name)
		}
		byName[tool.Name] = tool
	}
	for _, op := range ops {
		name := mcpToolName(op)
		tool, ok := byName[name]
		if !ok {
			t.Fatalf("op %s missing mcp tool %s", op.Name, name)
		}
		delete(byName, name)
		if tool.InputSchema["type"] != "object" {
			t.Fatalf("tool %s schema type=%v", name, tool.InputSchema["type"])
		}
		props, _ := tool.InputSchema["properties"].(map[string]any)
		if len(props) != len(op.Params) {
			t.Fatalf("tool %s properties=%d params=%d", name, len(props), len(op.Params))
		}
		var wantReq []string
		for _, p := range op.Params {
			if _, ok := props[p.Name]; !ok {
				t.Fatalf("tool %s missing param %s", name, p.Name)
			}
			if p.Required {
				wantReq = append(wantReq, p.Name)
			}
		}
		gotReq, _ := tool.InputSchema["required"].([]string)
		if strings.Join(gotReq, ",") != strings.Join(wantReq, ",") {
			t.Fatalf("tool %s required=%v want=%v", name, gotReq, wantReq)
		}
	}
	if len(byName) != 0 {
		t.Fatalf("mcp tools with no op: %v", byName)
	}
	foundCall, foundStatus, foundMCP := false, false, false
	for _, tool := range tools {
		switch tool.Name {
		case "device_call":
			foundCall = true
		case "device_status":
			foundStatus = true
		case "mcp":
			foundMCP = true
		}
	}
	if !foundCall {
		t.Fatal("missing device_call")
	}
	if !foundStatus {
		t.Fatal("missing device_status")
	}
	if foundMCP {
		t.Fatal("mcp mode must not be a tool")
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
			"params":  map[string]any{"name": "not_a_tool"},
		},
	)
	if len(resps) != 4 {
		t.Fatalf("responses=%d", len(resps))
	}
	for i, resp := range resps[1:] {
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

func TestServeMCPRejectsUninitializedCall(t *testing.T) {
	resps := serveMsgs(t, nil, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	if len(resps) != 1 {
		t.Fatalf("responses=%d", len(resps))
	}
	var parsed struct {
		Error *struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(mustMarshal(t, resps[0]), &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.Error == nil || parsed.Error.Code != -32600 {
		t.Fatalf("got %+v", parsed.Error)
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
