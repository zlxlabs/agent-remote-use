package client

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func init() {
	Register(Op{
		Name: "mcp",
		Use:  "mcp",
		Run: func(env *Env, _ map[string]string) error {
			return ServeMCP(os.Stdin, os.Stdout, env)
		},
	})
}

const mcpProtocolVersion = "2024-11-05"

var mcpAgentTools = []string{
	"lease_acquire",
	"lease_extend",
	"lease_renew",
	"lease_release",
	"file_put",
	"file_get",
	"device_status",
	"device_tools",
	"device_call",
	"device_exec",
	"call_result",
	"call_cancel",
	"evidence_export",
}

type mcpTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

type mcpContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type mcpToolResult struct {
	Content []mcpContent `json:"content"`
	IsError bool         `json:"isError,omitempty"`
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

type rpcError struct {
	Code    int          `json:"code"`
	Message string       `json:"message"`
	Data    *proto.Error `json:"data,omitempty"`
}

func isMCPAgentTool(name string) bool {
	for _, n := range mcpAgentTools {
		if n == name {
			return true
		}
	}
	return false
}

func mcpToolName(op Op) string {
	switch op.Name {
	case "call":
		return "device_call"
	case "call result":
		return "call_result"
	case "status":
		return "device_status"
	default:
		return strings.ReplaceAll(op.Name, ".", "_")
	}
}

func mcpPropSchema(kind string) map[string]any {
	switch kind {
	case "int":
		return map[string]any{"type": "integer"}
	case "json":
		return map[string]any{"type": "object"}
	default:
		return map[string]any{"type": "string"}
	}
}

func mcpInputSchema(op Op) map[string]any {
	props := make(map[string]any, len(op.Params))
	required := make([]string, 0, len(op.Params))
	for _, p := range op.Params {
		props[p.Name] = mcpPropSchema(p.Schema)
		if p.Required {
			required = append(required, p.Name)
		}
	}
	schema := map[string]any{
		"type":                 "object",
		"properties":           props,
		"additionalProperties": false,
	}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

func mcpTools() []mcpTool {
	var tools []mcpTool
	for _, op := range Table() {
		name := mcpToolName(op)
		if !isMCPAgentTool(name) {
			continue
		}
		tools = append(tools, mcpTool{
			Name:        name,
			Description: op.Use,
			InputSchema: mcpInputSchema(op),
		})
	}
	return tools
}

func invalidParams(msg string) *rpcError {
	return &rpcError{
		Code:    -32602,
		Message: proto.MCP_INVALID_PARAMS + ": " + msg,
		Data:    proto.NewError(proto.MCP_INVALID_PARAMS, msg),
	}
}

func coerceParam(p Param, raw json.RawMessage) (string, *rpcError) {
	switch p.Schema {
	case "int":
		var n int64
		if err := json.Unmarshal(raw, &n); err != nil {
			return "", invalidParams(p.Name + " must be integer")
		}
		return strconv.FormatInt(n, 10), nil
	case "json":
		if !json.Valid(raw) {
			return "", invalidParams(p.Name + " must be json")
		}
		return string(raw), nil
	default:
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return "", invalidParams(p.Name + " must be string")
		}
		return s, nil
	}
}

func coerceArgs(op Op, raw json.RawMessage) (map[string]string, *rpcError) {
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		raw = []byte("{}")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, invalidParams("arguments must be an object")
	}
	known := make(map[string]Param, len(op.Params))
	for _, p := range op.Params {
		known[p.Name] = p
	}
	out := make(map[string]string, len(op.Params))
	for _, p := range op.Params {
		out[p.Name] = ""
	}
	for k, v := range obj {
		p, ok := known[k]
		if !ok {
			return nil, invalidParams("unknown param " + k)
		}
		s, re := coerceParam(p, v)
		if re != nil {
			return nil, re
		}
		out[k] = s
	}
	fillEnvDefaults(out)
	for _, p := range op.Params {
		if p.Required && out[p.Name] == "" {
			return nil, invalidParams("missing " + p.Name)
		}
	}
	return out, nil
}

func writeRPC(enc *json.Encoder, id json.RawMessage, result any, re *rpcError) error {
	resp := map[string]any{"jsonrpc": "2.0"}
	if len(id) > 0 {
		resp["id"] = id
	} else {
		resp["id"] = nil
	}
	if re != nil {
		resp["error"] = re
	} else {
		resp["result"] = result
	}
	return enc.Encode(resp)
}

func callTool(env *Env, params json.RawMessage) (mcpToolResult, *rpcError) {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(params, &p); err != nil || p.Name == "" {
		return mcpToolResult{}, invalidParams("tool name required")
	}
	if !isMCPAgentTool(p.Name) {
		return mcpToolResult{}, invalidParams("unknown tool " + p.Name)
	}
	var op Op
	found := false
	for _, candidate := range Table() {
		if mcpToolName(candidate) == p.Name {
			op, found = candidate, true
			break
		}
	}
	if !found {
		return mcpToolResult{}, invalidParams("unknown tool " + p.Name)
	}
	args, re := coerceArgs(op, p.Arguments)
	if re != nil {
		return mcpToolResult{}, re
	}
	var buf bytes.Buffer
	runEnv := &Env{Gateway: env.Gateway, Token: env.Token, Stdout: &buf, Stderr: env.Stderr}
	if err := op.Run(runEnv, args); err != nil {
		return mcpToolResult{
			Content: []mcpContent{{Type: "text", Text: err.Error()}},
			IsError: true,
		}, nil
	}
	return mcpToolResult{
		Content: []mcpContent{{Type: "text", Text: strings.TrimRight(buf.String(), "\n")}},
	}, nil
}

func serveOne(enc *json.Encoder, raw json.RawMessage, env *Env, initialized *bool) error {
	if len(raw) > 0 && raw[0] == '[' {
		return proto.NewError(proto.BAD_REQUEST, "batch JSON-RPC not supported")
	}
	var req rpcRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return writeRPC(enc, nil, nil, &rpcError{Code: -32700, Message: "parse error"})
	}
	notify := len(req.ID) == 0
	if req.JSONRPC != "2.0" || req.Method == "" {
		if notify {
			return nil
		}
		return writeRPC(enc, req.ID, nil, &rpcError{Code: -32600, Message: "invalid request"})
	}
	if req.Method == "notifications/initialized" {
		return nil
	}
	if notify {
		return nil
	}
	if req.Method == "initialize" {
		*initialized = true
		return writeRPC(enc, req.ID, map[string]any{
			"protocolVersion": mcpProtocolVersion,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "aru", "version": proto.ProtocolVersion},
		}, nil)
	}
	if !*initialized {
		return writeRPC(enc, req.ID, nil, &rpcError{Code: -32600, Message: "not initialized"})
	}
	switch req.Method {
	case "tools/list":
		return writeRPC(enc, req.ID, map[string]any{"tools": mcpTools()}, nil)
	case "tools/call":
		result, re := callTool(env, req.Params)
		if re != nil {
			return writeRPC(enc, req.ID, nil, re)
		}
		return writeRPC(enc, req.ID, result, nil)
	default:
		return writeRPC(enc, req.ID, nil, &rpcError{Code: -32601, Message: "method not found"})
	}
}

func ServeMCP(in io.Reader, out io.Writer, env *Env) error {
	if env == nil {
		return proto.NewError(proto.BAD_REQUEST, "mcp env required")
	}
	dec := json.NewDecoder(in)
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)
	initialized := false
	for {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
		if err := serveOne(enc, raw, env, &initialized); err != nil {
			return err
		}
	}
}
