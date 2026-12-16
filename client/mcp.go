package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func init() {
	Register(Op{
		Name:    "mcp",
		Use:     "mcp",
		Summary: "Serve the MCP stdio endpoint generated from the operation table.",
		Run: func(env *Env, _ map[string]string) error {
			return ServeMCP(os.Stdin, os.Stdout, env)
		},
	})
}

const mcpProtocolVersion = "2024-11-05"

const mcpInitializeInstructions = "Use device_tools to discover available actions and parameters. On RESULT_UNKNOWN, inspect the original call with call_result and check device state; never resend automatically. Use aru-file:<id> for file inputs, and release the lease when finished."

const mcpInlineImageLimit = 5 << 20

// mcpReturnBudget 是每个 MCP 工具调用的返回预算（issue #224：Cursor、
// Claude Desktop 客户端 60 秒硬超时且 Cursor 超时后自动重试同一调用，
// 预算留 15 秒余量，保证网关先到点返回 BUSY / RUNNING）。
const mcpReturnBudget = 45 * time.Second

// mcpPollInterval 是 device_call 预算内轮询调用状态的间隔。
const mcpPollInterval = 500 * time.Millisecond

// mcpBudgetRunningNote 是 device_call 超预算返回的 note 文案；
// MCP_BUDGET_RUNNING 是失败可见性标记，需可 grep。
const mcpBudgetRunningNote = "MCP_BUDGET_RUNNING: return budget reached; last status preserved; poll with call_result"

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
	"fs_pull",
	"fs_push",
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
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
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

// mcpLeaseMemory 是 MCP 进程内记住的当前租约：只活在 ServeMCP 这一次
// stdio 会话里，不落盘、不跨进程。ServeMCP 串行读 stdin，device_exec 续租
// 在别的 goroutine，读写都走这把锁。
type mcpLeaseMemory struct {
	mu sync.Mutex
	id string
}

func (m *mcpLeaseMemory) get() string {
	if m == nil {
		return ""
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.id
}

func (m *mcpLeaseMemory) set(id string) {
	if m == nil || id == "" {
		return
	}
	m.mu.Lock()
	m.id = id
	m.mu.Unlock()
}

func (m *mcpLeaseMemory) clearIf(id string) {
	if m == nil || id == "" {
		return
	}
	m.mu.Lock()
	if m.id == id {
		m.id = ""
	}
	m.mu.Unlock()
}

// leaseIDFromAcquireJSON 取 acquire 响应里的 lease 句柄（#215：MCP 记忆
// 与回填都用句柄）。
func leaseIDFromAcquireJSON(text string) string {
	var out struct {
		Lease string `json:"lease"`
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		return ""
	}
	return out.Lease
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
	case "call cancel":
		return "call_cancel"
	case "exec":
		return "device_exec"
	case "evidence":
		return "evidence_export"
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
	case "bool":
		return map[string]any{"type": "boolean"}
	case "array":
		return map[string]any{"type": "array", "items": map[string]any{"type": "string"}}
	case "json":
		return map[string]any{"type": "object"}
	default:
		return map[string]any{"type": "string"}
	}
}

func mcpHasInput(op Op, p Param) bool {
	if op.Name == "file.get" && p.Name == "out" {
		return false
	}
	// fs_pull 由 MCP 侧决定落盘位置（保留原文件名的临时子目录），不接受 --out。
	if op.Name == "fs.pull" && p.Name == "out" {
		return false
	}
	return op.Name != "status" || p.Name != "json" && p.Name != "watch"
}

func mcpInputSchema(op Op) map[string]any {
	props := make(map[string]any, len(op.Params)+1)
	required := make([]string, 0, len(op.Params)+1)
	for _, p := range op.Params {
		if !mcpHasInput(op, p) {
			continue
		}
		schema := mcpPropSchema(p.Schema)
		if p.Help != "" {
			schema["description"] = p.Help
		}
		props[p.Name] = schema
		if p.Required && p.Name != "lease" {
			required = append(required, p.Name)
		}
	}
	if op.Positional != "" {
		schema := mcpPropSchema("string")
		if op.PositionalHelp != "" {
			schema["description"] = op.PositionalHelp
		}
		props[op.Positional] = schema
		if op.Positional != "lease" {
			required = append(required, op.Positional)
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
			Description: op.Summary,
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
	case "bool":
		var b bool
		if err := json.Unmarshal(raw, &b); err != nil {
			return "", invalidParams(p.Name + " must be boolean")
		}
		if b {
			return "1", nil
		}
		return "", nil
	case "array":
		// 字符串数组（device_exec 的 argv）：以 \x00 连接存入 args，
		// 与 CLI ArgsName 的变长编码一致。
		var items []string
		if err := json.Unmarshal(raw, &items); err != nil {
			return "", invalidParams(p.Name + " must be an array of strings")
		}
		return strings.Join(items, "\x00"), nil
	case "json":
		// schema 声明 object（PR #4 收口：声明类型与实际接受一致），
		// 其他 JSON 值拒绝。
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(raw, &obj); err != nil {
			return "", invalidParams(p.Name + " must be an object")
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
	return coerceArgsWithMem(op, raw, nil)
}

func coerceArgsWithMem(op Op, raw json.RawMessage, mem *mcpLeaseMemory) (map[string]string, *rpcError) {
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		raw = []byte("{}")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, invalidParams("arguments must be an object")
	}
	known := make(map[string]Param, len(op.Params)+1)
	for _, p := range op.Params {
		if !mcpHasInput(op, p) {
			continue
		}
		known[p.Name] = p
	}
	if op.Positional != "" {
		known[op.Positional] = Param{Name: op.Positional, Schema: "string"}
	}
	// 省略的可选参数不进 out（PR #4 收口：不预填空串）；显式传入的按
	// schema 类型 coerce。缺失键在 Run 里读出零值，与空串同义。
	out := make(map[string]string, len(op.Params))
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
	// 省略键语义适配：op 声明了 lease 且未传时，按「显式 > 进程内记住的
	// 租约 > ARU_LEASE」填（RunCLI 路径键恒存在；MCP 路径省略时键缺失）。
	if _, declared := known["lease"]; declared && out["lease"] == "" {
		if id := mem.get(); id != "" {
			out["lease"] = id
		} else {
			out["lease"] = os.Getenv("ARU_LEASE")
		}
	}
	for _, p := range op.Params {
		if !mcpHasInput(op, p) {
			continue
		}
		if p.Required && out[p.Name] == "" {
			return nil, invalidParams("missing " + p.Name)
		}
	}
	if op.Positional != "" && out[op.Positional] == "" {
		return nil, invalidParams("missing " + op.Positional)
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

func callTool(env *Env, params json.RawMessage, mem *mcpLeaseMemory) (mcpToolResult, *rpcError) {
	return callToolWithClock(env, params, mem, mcpReturnBudget, time.Now)
}

func callToolWithClock(env *Env, params json.RawMessage, mem *mcpLeaseMemory, budget time.Duration, now func() time.Time) (mcpToolResult, *rpcError) {
	return callToolUntil(env, params, mem, now().Add(budget), now)
}

func callToolUntil(env *Env, params json.RawMessage, mem *mcpLeaseMemory, deadline time.Time, now func() time.Time) (mcpToolResult, *rpcError) {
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
	args, re := coerceArgsWithMem(op, p.Arguments, mem)
	if re != nil {
		return mcpToolResult{}, re
	}
	// device_exec 是长调用：立即返回调用 ID，MCP 进程内部每 60 秒续租
	// （调用即续期的延续），Agent 用 call_result 轮询（设计「长调用」）。
	if p.Name == "device_exec" {
		return deviceExecMCP(env, op, args)
	}
	// device_call 受统一返回预算约束：wait=false 发起（恰好一次）后进程内
	// 轮询，超预算返回最后状态，Agent 用 call_result 续查（issue #224）。
	if p.Name == "device_call" {
		return deviceCallMCPUntil(env, args, deadline, mcpPollInterval, now)
	}
	// fs_pull / fs_push 是两步组合命令（调用 + 文件通道）：全部阶段都受
	// 返回预算约束，超预算按阶段分别报 RUNNING（调用已发出）或 MCP_TIMEOUT。
	if p.Name == "fs_pull" {
		return fsPullMCP(env, args, deadline, now)
	}
	if p.Name == "fs_push" {
		return fsPushMCP(env, args, deadline, now)
	}
	if p.Name == "file_get" {
		return fileGetMCP(env, args["id"], args["lease"], deadline)
	}
	// lease_acquire 与 file_put 都受 MCP 返回预算限制；前者还需把排队等待截短。
	var ctx context.Context
	var cancel context.CancelFunc
	if p.Name == "lease_acquire" || p.Name == "file_put" {
		if p.Name == "lease_acquire" {
			clampLeaseWaitUntil(args, deadline, now)
		}
		ctx, cancel = context.WithDeadline(context.Background(), deadline)
		defer cancel()
	}
	var buf bytes.Buffer
	runEnv := &Env{Gateway: env.Gateway, Token: env.Token, Pin: env.Pin, Stdout: &buf, Stderr: env.Stderr, Context: ctx}
	if err := op.Run(runEnv, args); err != nil {
		if p.Name == "file_put" && ctx.Err() == context.DeadlineExceeded {
			return mcpToolError(proto.NewError(proto.INTERNAL, "MCP_TIMEOUT: file_put exceeded return budget")), nil
		}
		if p.Name == "lease_acquire" {
			var pe *proto.Error
			if !errors.As(err, &pe) {
				return mcpLeaseResultUnknown(), nil
			}
		}
		return mcpToolError(err), nil
	}
	if p.Name == "file_put" && ctx.Err() == context.DeadlineExceeded {
		return mcpToolError(proto.NewError(proto.INTERNAL, "MCP_TIMEOUT: file_put exceeded return budget")), nil
	}
	text := strings.TrimRight(buf.String(), "\n")
	switch p.Name {
	case "lease_acquire":
		mem.set(leaseIDFromAcquireJSON(text))
	case "lease_release":
		if args["resource"] == "" {
			mem.clearIf(args["lease"])
		}
	}
	return mcpToolResult{
		Content: []mcpContent{{Type: "text", Text: text}},
	}, nil
}

func mcpToolError(err error) mcpToolResult {
	return mcpToolResult{Content: []mcpContent{{Type: "text", Text: err.Error()}}, IsError: true}
}

func fileGetMCP(env *Env, id, leaseHandle string, deadline time.Time) (mcpToolResult, *rpcError) {
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	resp, err := (&Client{Gateway: env.Gateway, Token: env.Token, Pin: env.Pin}).StreamWithContext(ctx, http.MethodGet,
		"/v1/files/"+url.PathEscape(id)+"?lease="+url.QueryEscape(leaseHandle), nil, -1)
	if err != nil {
		return mcpTransferError(ctx, "file_get", err), nil
	}
	defer resp.Body.Close()
	h := sha256.New()
	data, err := io.ReadAll(io.TeeReader(io.LimitReader(resp.Body, mcpInlineImageLimit+1), h))
	if err != nil {
		return mcpTransferError(ctx, "file_get", err), nil
	}
	if ctx.Err() != nil {
		return mcpTransferError(ctx, "file_get", ctx.Err()), nil
	}
	if int64(len(data)) <= mcpInlineImageLimit {
		if err := verifyFileIntegrity(hex.EncodeToString(h.Sum(nil)), int64(len(data)), resp.Header); err != nil {
			return mcpToolError(err), nil
		}
		mimeType := http.DetectContentType(data)
		if strings.HasPrefix(mimeType, "image/") {
			if ctx.Err() != nil {
				return mcpTransferError(ctx, "file_get", ctx.Err()), nil
			}
			return mcpToolResult{Content: []mcpContent{{Type: "image", Data: base64.StdEncoding.EncodeToString(data), MimeType: mimeType}}}, nil
		}
	}
	name := safeMCPFileName(resp.Header.Get("X-ARU-File-Name"), id)
	tempDir, err := os.MkdirTemp(os.TempDir(), "aru-file-*")
	if err != nil {
		return mcpToolError(err), nil
	}
	path := filepath.Join(tempDir, name)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		_ = os.RemoveAll(tempDir)
		return mcpToolError(err), nil
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(tempDir)
		}
	}()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return mcpTransferError(ctx, "file_get", err), nil
	}
	rest := int64(0)
	if int64(len(data)) > mcpInlineImageLimit {
		rest, err = io.Copy(io.MultiWriter(f, h), resp.Body)
		if err != nil {
			_ = f.Close()
			return mcpTransferError(ctx, "file_get", err), nil
		}
	}
	if err := f.Close(); err != nil {
		return mcpToolError(err), nil
	}
	if err := verifyFileIntegrity(hex.EncodeToString(h.Sum(nil)), int64(len(data))+rest, resp.Header); err != nil {
		return mcpToolError(err), nil
	}
	if ctx.Err() != nil {
		return mcpTransferError(ctx, "file_get", ctx.Err()), nil
	}
	cleanup = false
	return mcpToolResult{Content: []mcpContent{{Type: "text", Text: path}}}, nil
}

func mcpTransferError(ctx context.Context, tool string, err error) mcpToolResult {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return mcpToolError(proto.NewError(proto.INTERNAL, "MCP_TIMEOUT: "+tool+" exceeded return budget"))
	}
	return mcpToolError(err)
}

func safeMCPFileName(encoded, id string) string {
	name, err := url.QueryUnescape(encoded)
	if err == nil && proto.ValidFileName(name) {
		return name
	}
	var safe strings.Builder
	for _, r := range id {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-_", r) {
			safe.WriteRune(r)
		} else {
			safe.WriteByte('_')
		}
	}
	return "file-" + safe.String()
}

// renewLoopInterval 是 MCP 长调用期间的续期周期（设计「60 秒续期循环」）。
const renewLoopInterval = 60 * time.Second

// renewLoopMax 是续期循环的寿命上限（exec 调用上限 30 分钟 + 轮询余量），
// 兜底退出避免调用永不终态时 goroutine 泄漏。
const renewLoopMax = 35 * time.Minute

// deviceExecMCP 以 wait=false 发起 exec 调用，立即返回调用 ID；后台循环
// 每 60 秒续租并在调用到达终态后停止。续期失败即停（不重试，至多一次）。
func deviceExecMCP(env *Env, op Op, args map[string]string) (mcpToolResult, *rpcError) {
	execParams, err := buildExecArgs(args)
	if err != nil {
		return mcpToolResult{
			Content: []mcpContent{{Type: "text", Text: err.Error()}},
			IsError: true,
		}, nil
	}
	callID := args["call_id"]
	if callID == "" {
		id, err := proto.NewID("c_")
		if err != nil {
			return mcpToolResult{
				Content: []mcpContent{{Type: "text", Text: err.Error()}},
				IsError: true,
			}, nil
		}
		callID = id
	}
	// call_id 由 submitCall 统一写入 body；响应丢失时走 mcpCallResultUnknown。
	body := map[string]any{
		"lease_id": args["lease"],
		"resource": "exec",
		"tool":     "exec",
		"params":   execParams,
		"wait":     false,
	}
	var out struct {
		CallID string `json:"call_id"`
		Status string `json:"status"`
	}
	c := &Client{Gateway: env.Gateway, Token: env.Token, Pin: env.Pin}
	if err := submitCall(context.Background(), c, callID, body, &out); err != nil {
		var uce *UncertainCallError
		if errors.As(err, &uce) {
			return mcpCallResultUnknown(uce.CallID), nil
		}
		return mcpToolResult{
			Content: []mcpContent{{Type: "text", Text: err.Error()}},
			IsError: true,
		}, nil
	}
	go renewLoop(env, args["lease"], out.CallID)
	b, err := json.Marshal(map[string]any{
		"call_id": out.CallID,
		"status":  out.Status,
		"note":    "long call; poll with call_result; lease renewed every 60s until terminal",
	})
	if err != nil {
		return mcpToolResult{
			Content: []mcpContent{{Type: "text", Text: err.Error()}},
			IsError: true,
		}, nil
	}
	return mcpToolResult{
		Content: []mcpContent{{Type: "text", Text: string(b)}},
	}, nil
}

// mcpMarshalJSON 以 printJSON 同样的编码路径序列化工具结果文本
// （SetEscapeHTML(false)，去尾换行），保证终态结果与 op.Run 输出逐字段一致。
func mcpMarshalJSON(v any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimRight(buf.String(), "\n"), nil
}

// renewLoop 每 60 秒查一次调用状态，仍非终态则续租；终态、续期失败或达到
// 寿命上限即停。设计：调用即续期的长调用延伸，Agent 侧轮询不受影响。
func renewLoop(env *Env, leaseID, callID string) {
	renewLoopWith(env, leaseID, callID, renewLoopInterval)
}

// renewLoopWith 是 renewLoop 的可注入间隔版（时序不靠真实 60 秒等待，
// 测试用短间隔驱动同样的循环逻辑）。
func renewLoopWith(env *Env, leaseID, callID string, interval time.Duration) {
	c := &Client{Gateway: env.Gateway, Token: env.Token, Pin: env.Pin}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	deadline := time.Now().Add(renewLoopMax)
	for {
		select {
		case <-ticker.C:
		}
		if time.Now().After(deadline) {
			return
		}
		var st struct {
			Status string `json:"status"`
		}
		if err := c.Do("GET", "/v1/calls/"+callID, nil, &st); err != nil {
			return
		}
		if st.Status != proto.CallRunning && st.Status != proto.CallUnknown {
			return
		}
		var r map[string]any
		if err := c.Do("POST", "/v1/leases/renew", map[string]any{"lease_id": leaseID}, &r); err != nil {
			return
		}
	}
}

func serveOne(enc *json.Encoder, raw json.RawMessage, env *Env, initialized *bool, mem *mcpLeaseMemory, deadline time.Time, now func() time.Time) error {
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
			"instructions":    mcpInitializeInstructions,
		}, nil)
	}
	if !*initialized {
		return writeRPC(enc, req.ID, nil, &rpcError{Code: -32600, Message: "not initialized"})
	}
	switch req.Method {
	case "tools/list":
		return writeRPC(enc, req.ID, map[string]any{"tools": mcpTools()}, nil)
	case "tools/call":
		if !now().Before(deadline) {
			return writeRPC(enc, req.ID, mcpToolError(errors.New("mcp-request-expired-before-dispatch: request was not dispatched; safe to initiate again")), nil)
		}
		result, re := callToolUntil(env, req.Params, mem, deadline, now)
		if re != nil {
			return writeRPC(enc, req.ID, nil, re)
		}
		return writeRPC(enc, req.ID, result, nil)
	default:
		return writeRPC(enc, req.ID, nil, &rpcError{Code: -32601, Message: "method not found"})
	}
}

func ServeMCP(in io.Reader, out io.Writer, env *Env) error {
	return serveMCPWithClock(in, out, env, time.Now)
}
