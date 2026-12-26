package lcu

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	lcudecl "github.com/zlxlabs/agent-remote-use/adapter/lcu/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

const (
	resourceName           = "desktop:lcu"
	maxImageBytes          = 5 << 20
	startupFailureCooldown = 30 * time.Second
)

// CallInfo 是节点可信注入的租约及文件上下文，不接受调用方自行填充。
type CallInfo struct {
	LeaseID    string
	DispatchID string
	LeaseDir   string
}

type Option func(*options)
type options struct {
	goos         string
	homeDir      string
	onLost       func(resource, leaseID string)
	versionCheck func(bin, want string) error
}

func WithGOOS(goos string) Option                         { return func(o *options) { o.goos = goos } }
func WithHomeDir(home string) Option                      { return func(o *options) { o.homeDir = home } }
func WithOnLost(fn func(resource, leaseID string)) Option { return func(o *options) { o.onLost = fn } }
func WithVersionCheck(fn func(bin, want string) error) Option {
	return func(o *options) { o.versionCheck = fn }
}

type Adapter struct {
	cfg      Config
	opts     options
	mu       sync.Mutex
	sessions map[string]*leaseSession
	started  bool
	closed   bool

	startMu  sync.Mutex // 串行化启动探针，不占用租约会话的锁。
	probeErr error
	retryAt  time.Time

	jsWaitContext func(timeoutMS int) (context.Context, context.CancelFunc)
}

type leaseSession struct {
	leaseID        string
	busy           bool
	cleaning       bool
	cleanupRunning bool
	cleanupDone    chan struct{}
	cleanupErr     error
	idle           chan struct{}
	worker         *lcuWorker
	mu             sync.Mutex
	inJS           bool
	sessionID      string
	turnID         string
	approvals      []approvalRecord
	instructions   string
	toolNames      []string
}

type approvalRecord struct {
	BundleID string `json:"bundle_id"`
	Decision string `json:"decision"`
	Scope    string `json:"scope"`
}

type lcuWorker struct {
	cmd            *exec.Cmd
	stdin          io.WriteCloser
	client         *mcpClient
	wait           chan struct{}
	waitErr        error
	unexpectedExit bool // published by closing wait
	exitMu         sync.Mutex
	intentional    bool // guarded by exitMu
}

type initializeResult struct {
	Instructions string `json:"instructions"`
}
type toolsResult struct {
	Tools []struct {
		Name string `json:"name"`
	} `json:"tools"`
}

func New(cfg Config, opts ...Option) (*Adapter, error) {
	var o options
	for _, apply := range opts {
		apply(&o)
	}
	if o.goos == "" {
		o.goos = runtimeGOOS()
	}
	if o.homeDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("resolve home directory: %w", err)
		}
		o.homeDir = home
	}
	if o.versionCheck == nil {
		o.versionCheck = checkVersion
	}
	validated, err := normalizeConfig(cfg)
	if err != nil {
		return nil, err
	}
	if o.goos != "darwin" {
		return nil, proto.NewError(proto.TOOL_UNAVAILABLE, "lcu is supported only on macOS (darwin)")
	}
	st, err := os.Stat(validated.Bin)
	if err != nil {
		return nil, proto.NewError(proto.TOOL_UNAVAILABLE, "lcu binary unavailable: "+err.Error())
	}
	if st.IsDir() || st.Mode()&0111 == 0 {
		return nil, proto.NewError(proto.TOOL_UNAVAILABLE, "lcu bin must be an executable file")
	}
	return &Adapter{cfg: validated, opts: o, sessions: make(map[string]*leaseSession)}, nil
}

func (*Adapter) Decl() proto.AdapterDecl { return lcudecl.Declaration }

func (a *Adapter) Start() error { return a.Health() }

// Health 验证版本、Sky socket 限制和 MCP 握手；只有失败才在冷却后重新探测。
func (a *Adapter) Health() error {
	a.startMu.Lock()
	defer a.startMu.Unlock()
	a.mu.Lock()
	started, closed := a.started, a.closed
	a.mu.Unlock()
	if closed {
		return proto.NewError(proto.TOOL_UNAVAILABLE, "lcu adapter is closed")
	}
	if started {
		return nil
	}
	if time.Now().Before(a.retryAt) {
		return a.probeErr
	}
	if err := a.probeStartup(); err != nil {
		a.probeErr = proto.NewError(proto.TOOL_UNAVAILABLE, err.Error())
		a.retryAt = time.Now().Add(startupFailureCooldown)
		return a.probeErr
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return proto.NewError(proto.TOOL_UNAVAILABLE, "lcu adapter closed during startup")
	}
	a.probeErr = nil
	a.started = true
	return nil
}

func (a *Adapter) probeStartup() error {
	if err := validateSocketPath(a.opts.homeDir); err != nil {
		return err
	}
	if err := a.opts.versionCheck(a.cfg.Bin, a.cfg.Version); err != nil {
		return proto.NewError(proto.VERSION_MISMATCH, "lcu version check failed: "+err.Error())
	}
	probe := &leaseSession{leaseID: "start-probe"}
	worker, err := a.startWorker(probe, false)
	if err != nil {
		return err
	}
	if err := worker.close(); err != nil {
		return fmt.Errorf("close LCU startup probe: %w", err)
	}
	return nil
}

func (a *Adapter) Close() error {
	a.mu.Lock()
	a.closed = true
	leases := make([]string, 0, len(a.sessions))
	for leaseID := range a.sessions {
		leases = append(leases, leaseID)
	}
	a.mu.Unlock()
	var errs []error
	for _, leaseID := range leases {
		if err := a.CleanupSession(leaseID, resourceName); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (a *Adapter) InvokeCall(info CallInfo, tool string, params []byte) ([]byte, error) {
	if tool != "instructions" && tool != "js" && tool != "js_reset" {
		return nil, proto.NewError(proto.BAD_REQUEST, "unknown lcu action")
	}
	if info.LeaseID == "" {
		return nil, proto.NewError(proto.BAD_REQUEST, "lcu call requires lease id")
	}
	cleanParams, timeout, err := validateCallParams(tool, params, a.cfg.MaxTimeoutMS)
	if err != nil {
		return nil, err
	}
	if tool == "js" && (info.DispatchID == "" || !filepath.IsAbs(info.LeaseDir)) {
		return nil, proto.NewError(proto.BAD_REQUEST, "lcu js requires dispatch id and an absolute lease directory")
	}
	a.mu.Lock()
	if !a.started || a.closed {
		a.mu.Unlock()
		return nil, proto.NewError(proto.TOOL_UNAVAILABLE, "lcu adapter is not started")
	}
	s := a.sessions[info.LeaseID]
	if s != nil && (s.busy || s.cleaning) {
		a.mu.Unlock()
		return nil, proto.NewError(proto.BUSY, "lcu lease already has an active call or cleanup")
	}
	if s == nil {
		s = &leaseSession{leaseID: info.LeaseID}
		a.sessions[info.LeaseID] = s
	}
	s.busy = true
	s.idle = make(chan struct{})
	worker := s.worker
	a.mu.Unlock()

	if worker == nil {
		worker, err = a.startWorker(s, true)
		if err == nil {
			s.mu.Lock()
			s.worker = worker
			s.mu.Unlock()
		}
	}
	var result []byte
	if err == nil {
		switch tool {
		case "instructions":
			s.mu.Lock()
			result, err = json.Marshal(map[string]any{"instructions": s.instructions, "version": a.cfg.Version, "tools": s.toolNames})
			s.mu.Unlock()
		case "js":
			return a.invokeJS(info, cleanParams, timeout, s, worker)
		case "js_reset":
			result, err = a.resetSession(s, worker)
		}
	}
	a.releaseCall(s)
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (a *Adapter) startWorker(s *leaseSession, monitor bool) (*lcuWorker, error) {
	cmd := exec.Command(a.cfg.Bin)
	// Own stdout so Wait cannot close the read end before MCP drains the final reply.
	stdout, out, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("open LCU stdout: %w", err)
	}
	cmd.Stdout = out
	stdin, err := cmd.StdinPipe()
	if err != nil {
		_ = out.Close()
		_ = stdout.Close()
		return nil, fmt.Errorf("open LCU stdin: %w", err)
	}
	// Leave Stderr nil (the null device). A Go copy pipe would make Wait
	// depend on descendants closing inherited stderr, not just launcher exit.
	err = cmd.Start()
	_ = out.Close()
	if err != nil {
		_ = stdout.Close()
		return nil, proto.NewError(proto.TOOL_UNAVAILABLE, "start lcu: "+err.Error())
	}
	w := &lcuWorker{cmd: cmd, stdin: stdin, wait: make(chan struct{})}
	w.client = newMCPClient(stdout, stdin, func(c *mcpClient, req rpcFrame) { a.handleServerRequest(s, c, req) })
	go func() { w.publishExit(cmd.Wait()) }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var init initializeResult
	data, err := w.client.call(ctx, "initialize", map[string]any{
		"protocolVersion": "2025-06-18", "capabilities": map[string]any{"elicitation": map[string]any{}},
		"clientInfo": map[string]any{"name": "agent-remote-use", "version": "1"},
	})
	if err == nil {
		err = json.Unmarshal(data, &init)
	}
	if err == nil {
		err = w.client.notify("notifications/initialized", nil)
	}
	var tools toolsResult
	if err == nil {
		data, err = w.client.call(ctx, "tools/list", map[string]any{})
		if err == nil {
			err = json.Unmarshal(data, &tools)
		}
		if err == nil {
			err = validateTools(tools)
		}
	}
	if err != nil {
		_ = w.close()
		return nil, fmt.Errorf("LCU MCP startup handshake: %w", err)
	}
	if init.Instructions == "" { // Empty instructions can be a valid upstream response; retained exactly.
		init.Instructions = ""
	}
	s.mu.Lock()
	s.instructions = init.Instructions
	s.toolNames = make([]string, 0, len(tools.Tools))
	for _, t := range tools.Tools {
		s.toolNames = append(s.toolNames, t.Name)
	}
	s.mu.Unlock()
	if monitor && a.opts.onLost != nil {
		go w.reportExit(s.leaseID, a.opts.onLost)
	}
	return w, nil
}

func validateTools(result toolsResult) error {
	want := map[string]bool{"js": false, "js_add_node_module_dir": false, "js_reset": false, "turn_ended": false}
	if len(result.Tools) != len(want) {
		return fmt.Errorf("unexpected LCU tools/list shape: %d tools", len(result.Tools))
	}
	for _, tool := range result.Tools {
		if _, ok := want[tool.Name]; !ok || want[tool.Name] {
			return fmt.Errorf("unexpected or duplicate LCU tool %q", tool.Name)
		}
		want[tool.Name] = true
	}
	for name, found := range want {
		if !found {
			return fmt.Errorf("LCU tools/list is missing %q", name)
		}
	}
	return nil
}

func (a *Adapter) handleServerRequest(s *leaseSession, c *mcpClient, req rpcFrame) {
	result := map[string]any{"action": "cancel"}
	if req.Method == "elicitation/create" {
		result = a.elicitationDecision(s, req.Params)
	}
	_ = c.respond(req.ID, result)
}

func (a *Adapter) elicitationDecision(s *leaseSession, raw json.RawMessage) map[string]any {
	var shape map[string]json.RawMessage
	if json.Unmarshal(raw, &shape) != nil || len(shape) != 4 {
		return map[string]any{"action": "cancel"}
	}
	for _, key := range []string{"_meta", "message", "mode", "requestedSchema"} {
		if _, ok := shape[key]; !ok {
			return map[string]any{"action": "cancel"}
		}
	}
	var message string
	if json.Unmarshal(shape["message"], &message) != nil || message == "" || !recordedApprovalMetaShape(shape["_meta"]) {
		return map[string]any{"action": "cancel"}
	}
	var p struct {
		Mode   string                     `json:"mode"`
		Schema map[string]json.RawMessage `json:"requestedSchema"`
		Meta   struct {
			ApprovalKind string   `json:"codex_approval_kind"`
			ConnectorID  string   `json:"connector_id"`
			Persist      []string `json:"persist"`
			ToolParams   struct {
				App string `json:"app"`
			} `json:"tool_params"`
			Turn struct {
				SessionID string `json:"session_id"`
				TurnID    string `json:"turn_id"`
			} `json:"x-codex-turn-metadata"`
		} `json:"_meta"`
	}
	if json.Unmarshal(raw, &p) != nil || p.Mode != "form" || p.Meta.ApprovalKind != "mcp_tool_call" || p.Meta.ConnectorID != "computer-use" || p.Meta.ToolParams.App == "" || !emptyApprovalSchema(p.Schema) {
		return map[string]any{"action": "cancel"}
	}
	if !contains(p.Meta.Persist, "session") && !contains(p.Meta.Persist, "always") {
		return map[string]any{"action": "cancel"}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.inJS || p.Meta.Turn.SessionID == "" || p.Meta.Turn.TurnID == "" {
		return map[string]any{"action": "cancel"}
	}
	s.sessionID, s.turnID = p.Meta.Turn.SessionID, p.Meta.Turn.TurnID
	for _, id := range a.cfg.DenyBundleIDs {
		if id == p.Meta.ToolParams.App {
			s.approvals = append(s.approvals, approvalRecord{BundleID: p.Meta.ToolParams.App, Decision: "decline", Scope: "none"})
			return map[string]any{"action": "decline"}
		}
	}
	persist := ""
	switch a.cfg.AppApproval {
	case "session":
		if contains(p.Meta.Persist, "session") {
			persist = "session"
		}
	case "always":
		if contains(p.Meta.Persist, "always") {
			persist = "always"
		}
	case "cancel":
		s.approvals = append(s.approvals, approvalRecord{BundleID: p.Meta.ToolParams.App, Decision: "cancel", Scope: "none"})
		return map[string]any{"action": "cancel"}
	}
	if persist == "" {
		s.approvals = append(s.approvals, approvalRecord{BundleID: p.Meta.ToolParams.App, Decision: "cancel", Scope: "none"})
		return map[string]any{"action": "cancel"}
	}
	s.approvals = append(s.approvals, approvalRecord{BundleID: p.Meta.ToolParams.App, Decision: "accept", Scope: persist})
	return map[string]any{"action": "accept", "content": map[string]any{}, "_meta": map[string]any{"persist": persist}}
}

func recordedApprovalMetaShape(raw json.RawMessage) bool {
	var meta map[string]json.RawMessage
	if json.Unmarshal(raw, &meta) != nil || len(meta) != 10 {
		return false
	}
	for _, key := range []string{"codex_approval_kind", "connector_id", "connector_name", "persist", "progressToken", "riskLevel", "tool_name", "tool_params", "tool_params_display", "x-codex-turn-metadata"} {
		if _, ok := meta[key]; !ok {
			return false
		}
	}
	var params map[string]json.RawMessage
	if json.Unmarshal(meta["tool_params"], &params) != nil || len(params) != 1 || params["app"] == nil {
		return false
	}
	var turn map[string]json.RawMessage
	if json.Unmarshal(meta["x-codex-turn-metadata"], &turn) != nil || len(turn) != 2 || turn["session_id"] == nil || turn["turn_id"] == nil {
		return false
	}
	return true
}

func emptyApprovalSchema(schema map[string]json.RawMessage) bool {
	if len(schema) != 2 {
		return false
	}
	var typ string
	var properties map[string]json.RawMessage
	if json.Unmarshal(schema["type"], &typ) != nil || typ != "object" || json.Unmarshal(schema["properties"], &properties) != nil {
		return false
	}
	return len(properties) == 0
}

func contains(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

func (a *Adapter) processToolResult(raw json.RawMessage, info CallInfo, session *leaseSession) ([]byte, error) {
	var response struct {
		Content *[]struct {
			Type string `json:"type"`
			Text string `json:"text"`
			MIME string `json:"mimeType"`
			Data string `json:"data"`
		} `json:"content"`
		IsError *bool `json:"isError"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return nil, fmt.Errorf("decode LCU tools/call result: %w", err)
	}
	if response.IsError == nil || response.Content == nil {
		return nil, errors.New("LCU js result does not match the recorded tool response shape")
	}
	if *response.IsError {
		messages := make([]string, 0, len(*response.Content))
		for _, part := range *response.Content {
			if part.Type == "text" && part.Text != "" {
				messages = append(messages, part.Text)
			}
		}
		return nil, fmt.Errorf("LCU js error: %s", strings.Join(messages, "\n"))
	}
	out := map[string]any{"content": make([]map[string]string, 0)}
	textContent := make([]map[string]string, 0)
	imageSlot := 0
	omitted := 0
	for _, part := range *response.Content {
		switch part.Type {
		case "text":
			textContent = append(textContent, map[string]string{"type": "text", "text": part.Text})
		case "image":
			if imageSlot >= 4 {
				omitted++
				continue
			}
			if part.MIME != "image/jpeg" && part.MIME != "image/png" {
				return nil, fmt.Errorf("unsupported LCU image MIME type %q", part.MIME)
			}
			if len(part.Data) > base64.StdEncoding.EncodedLen(maxImageBytes) {
				return nil, fmt.Errorf("LCU image exceeds %d-byte limit", maxImageBytes)
			}
			data, err := base64.StdEncoding.DecodeString(part.Data)
			if err != nil {
				return nil, fmt.Errorf("decode LCU image base64: %w", err)
			}
			if len(data) > maxImageBytes {
				return nil, fmt.Errorf("LCU image exceeds %d-byte limit", maxImageBytes)
			}
			ext := ".jpg"
			if part.MIME == "image/png" {
				ext = ".png"
			}
			name := fmt.Sprintf("lcu-%s-image-%d%s", safeFilePart(info.DispatchID), imageSlot+1, ext)
			path := filepath.Join(info.LeaseDir, name)
			if err := os.WriteFile(path, data, 0600); err != nil {
				return nil, fmt.Errorf("write LCU image: %w", err)
			}
			imageSlot++
			out[fmt.Sprintf("image_%d", imageSlot)] = path
		default:
			return nil, fmt.Errorf("unknown LCU content type %q", part.Type)
		}
	}
	out["content"] = textContent
	session.mu.Lock()
	out["approvals"] = append([]approvalRecord{}, session.approvals...)
	session.mu.Unlock()
	if omitted > 0 {
		out["images_omitted"] = omitted
	}
	return json.Marshal(out)
}

var safePart = regexp.MustCompile(`[^A-Za-z0-9_-]`)

func safeFilePart(value string) string {
	return strings.Trim(safePart.ReplaceAllString(value, "_"), "_")
}

func (a *Adapter) resetSession(s *leaseSession, w *lcuWorker) ([]byte, error) {
	s.mu.Lock()
	sessionID, turnID := s.sessionID, s.turnID
	s.mu.Unlock()
	if sessionID != "" && turnID != "" {
		if _, err := callTool(w, "turn_ended", map[string]any{"hook_event_name": "Stop", "session_id": sessionID, "turn_id": turnID}); err != nil {
			return nil, fmt.Errorf("LCU turn_ended failed: %w", err)
		}
		s.mu.Lock()
		s.sessionID, s.turnID = "", ""
		s.mu.Unlock()
	}
	result, err := callTool(w, "js_reset", map[string]any{})
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.sessionID, s.turnID = "", ""
	s.mu.Unlock()
	return result, nil
}

func callTool(w *lcuWorker, name string, args map[string]any) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return callToolContext(ctx, w, name, args)
}

func callToolContext(ctx context.Context, w *lcuWorker, name string, args map[string]any) ([]byte, error) {
	raw, err := w.client.call(ctx, "tools/call", map[string]any{"name": name, "arguments": args})
	if err != nil {
		return nil, err
	}
	var result struct {
		IsError *bool `json:"isError"`
		Content *[]struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, err
	}
	wantText := map[string]string{"turn_ended": "{}", "js_reset": "js kernel reset"}[name]
	if result.IsError == nil || *result.IsError || result.Content == nil || len(*result.Content) != 1 || (*result.Content)[0].Type != "text" || (*result.Content)[0].Text != wantText {
		return nil, errors.New("tool success response does not match the recorded LCU shape")
	}
	return json.Marshal(map[string]any{"content": *result.Content})
}

// CleanupSession retains the legacy interface while bounding the entire cleanup.
func (a *Adapter) CleanupSession(leaseID, resource string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return a.CleanupSessionContext(ctx, leaseID, resource)
}

func (a *Adapter) CleanupSessionContext(ctx context.Context, leaseID, resource string) error {
	if resource != "" && resource != resourceName {
		return nil
	}
	a.mu.Lock()
	s := a.sessions[leaseID]
	if s == nil {
		a.mu.Unlock()
		return nil
	}
	if s.cleanupRunning {
		done := s.cleanupDone
		a.mu.Unlock()
		select {
		case <-done:
			a.mu.Lock()
			err := s.cleanupErr
			a.mu.Unlock()
			return err
		case <-ctx.Done():
			return cleanupFailure(ctx.Err())
		}
	}
	s.cleaning, s.cleanupRunning, s.cleanupErr = true, true, nil
	s.cleanupDone = make(chan struct{})
	done := s.cleanupDone
	var idle chan struct{}
	if s.busy {
		idle = s.idle
	}
	a.mu.Unlock()
	finish := func(err error) error {
		a.mu.Lock()
		s.cleanupErr, s.cleanupRunning = err, false
		close(done)
		a.mu.Unlock()
		return err
	}
	if idle != nil {
		// Reserve part of the same budget for stopping and observing the worker.
		wait := workerExitGrace
		if deadline, ok := ctx.Deadline(); ok {
			remaining := time.Until(deadline)
			if remaining/2 < wait {
				wait = remaining / 2
			}
		}
		timer := time.NewTimer(wait)
		select {
		case <-idle:
			timer.Stop()
		case <-timer.C:
			// Even a confirmed launcher exit does not prove downstream work stopped.
			// Attempt termination, but require explicit manual clear for this session.
			s.mu.Lock()
			worker := s.worker
			s.mu.Unlock()
			if worker != nil {
				if err := worker.closeContext(ctx); err != nil {
					return finish(cleanupFailure(fmt.Errorf("worker did not become idle; process exit: %w", err)))
				}
			}
			return finish(cleanupFailure(fmt.Errorf("worker did not become idle before cleanup deadline")))
		case <-ctx.Done():
			timer.Stop()
			return finish(cleanupFailure(ctx.Err()))
		}
	}
	if s.worker == nil {
		a.mu.Lock()
		delete(a.sessions, leaseID)
		a.mu.Unlock()
		return finish(nil)
	}
	s.mu.Lock()
	sessionID, turnID := s.sessionID, s.turnID
	s.mu.Unlock()
	if sessionID != "" && turnID != "" {
		if _, err := callToolContext(ctx, s.worker, "turn_ended", map[string]any{"hook_event_name": "Stop", "session_id": sessionID, "turn_id": turnID}); err != nil {
			return finish(cleanupFailure(fmt.Errorf("turn_ended: %w", err)))
		}
		s.mu.Lock()
		s.sessionID, s.turnID = "", ""
		s.mu.Unlock()
	}
	if _, err := callToolContext(ctx, s.worker, "js_reset", map[string]any{}); err != nil {
		return finish(cleanupFailure(fmt.Errorf("js_reset: %w", err)))
	}
	if err := s.worker.closeContext(ctx); err != nil {
		return finish(cleanupFailure(fmt.Errorf("process exit: %w", err)))
	}
	a.mu.Lock()
	delete(a.sessions, leaseID)
	a.mu.Unlock()
	return finish(nil)
}

// ClearSession is reserved for explicit administrator confirmation. A worker
// exit alone is not sufficient evidence for automatic cleanup or recovery.
func (a *Adapter) ClearSession(leaseID, resource string) error {
	if resource != "" && resource != resourceName {
		return nil
	}
	a.mu.Lock()
	s := a.sessions[leaseID]
	if s == nil {
		a.mu.Unlock()
		return nil
	}
	if !s.cleanupRunning && !s.busy && s.worker != nil {
		select {
		case <-s.worker.wait:
			delete(a.sessions, leaseID)
			a.mu.Unlock()
			return nil
		default:
		}
	}
	a.mu.Unlock()
	return a.CleanupSession(leaseID, resource)
}

func cleanupFailure(err error) error { return fmt.Errorf("LCU-CLEANUP-FAILED: %w", err) }

func validateCallParams(tool string, raw []byte, maxTimeout int) (map[string]any, int, error) {
	if len(raw) == 0 {
		raw = []byte(`{}`)
	}
	var params map[string]json.RawMessage
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	if err := dec.Decode(&params); err != nil || params == nil {
		return nil, 0, proto.NewError(proto.BAD_REQUEST, "lcu params must be a JSON object")
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, 0, proto.NewError(proto.BAD_REQUEST, "lcu params contain trailing JSON")
	}
	allowed := map[string]bool{}
	switch tool {
	case "instructions", "js_reset":
	case "js":
		allowed = map[string]bool{"code": true, "timeout_ms": true, "title": true}
	}
	for key := range params {
		if !allowed[key] {
			return nil, 0, proto.NewError(proto.BAD_REQUEST, "unknown lcu parameter: "+key)
		}
	}
	if tool != "js" {
		return map[string]any{}, 0, nil
	}
	var code *string
	if err := json.Unmarshal(params["code"], &code); err != nil || code == nil {
		return nil, 0, proto.NewError(proto.BAD_REQUEST, "js requires code string")
	}
	timeout := DefaultTimeoutMS
	if maxTimeout < timeout {
		timeout = maxTimeout
	}
	args := map[string]any{"code": *code, "timeout_ms": timeout}
	if rawTimeout, ok := params["timeout_ms"]; ok {
		var n json.Number
		dec := json.NewDecoder(bytes.NewReader(rawTimeout))
		dec.UseNumber()
		if err := dec.Decode(&n); err != nil {
			return nil, 0, proto.NewError(proto.BAD_REQUEST, "timeout_ms must be an integer")
		}
		v, err := n.Int64()
		if err != nil || v < 1 || v > int64(maxTimeout) {
			return nil, 0, proto.NewError(proto.BAD_REQUEST, fmt.Sprintf("timeout_ms must be between 1 and %d", maxTimeout))
		}
		timeout = int(v)
		args["timeout_ms"] = timeout
	}
	if titleRaw, ok := params["title"]; ok {
		var title string
		if err := json.Unmarshal(titleRaw, &title); err != nil || len([]rune(title)) < 1 || len([]rune(title)) > 80 {
			return nil, 0, proto.NewError(proto.BAD_REQUEST, "title must contain 1 to 80 characters")
		}
		args["title"] = title
	}
	return args, timeout, nil
}

func runtimeGOOS() string { return runtime.GOOS }

func checkVersion(bin, want string) error {
	out, err := exec.Command(bin, "--version").Output()
	if err != nil {
		return err
	}
	for _, field := range strings.Fields(string(out)) {
		if strings.TrimPrefix(field, "v") == want {
			return nil
		}
	}
	return fmt.Errorf("reported version does not match configured version %q", want)
}
