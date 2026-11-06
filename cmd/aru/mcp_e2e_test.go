package main

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

type mcpClient struct {
	stdin  io.WriteCloser
	stdout *bufio.Scanner
	nextID int
}

func startMCP(t *testing.T, gw, token string) *mcpClient {
	t.Helper()
	cmd := exec.Command(aruBin, "mcp", "--gateway", gw, "--token", token)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_, _ = cmd.Process.Wait()
		}
	})
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	return &mcpClient{stdin: stdin, stdout: sc}
}

func (c *mcpClient) sendBytes(t *testing.T, method string, params any) []byte {
	t.Helper()
	c.nextID++
	req := map[string]any{"jsonrpc": "2.0", "id": c.nextID, "method": method}
	if params != nil {
		req["params"] = params
	}
	if err := json.NewEncoder(c.stdin).Encode(req); err != nil {
		t.Fatal(err)
	}
	if !c.stdout.Scan() {
		t.Fatalf("mcp eof method=%s err=%v", method, c.stdout.Err())
	}
	return append([]byte(nil), c.stdout.Bytes()...)
}

func (c *mcpClient) send(t *testing.T, method string, params any) map[string]json.RawMessage {
	t.Helper()
	raw := c.sendBytes(t, method, params)
	var resp map[string]json.RawMessage
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatal(err, string(raw))
	}
	if body, ok := resp["error"]; ok && len(body) > 0 && string(body) != "null" {
		t.Fatalf("rpc error method=%s body=%s", method, raw)
	}
	return resp
}

func (c *mcpClient) notify(t *testing.T, method string) {
	t.Helper()
	req := map[string]any{"jsonrpc": "2.0", "method": method}
	if err := json.NewEncoder(c.stdin).Encode(req); err != nil {
		t.Fatal(err)
	}
}

func (c *mcpClient) callToolBytes(t *testing.T, name string, args map[string]any) []byte {
	t.Helper()
	raw := c.sendBytes(t, "tools/call", map[string]any{"name": name, "arguments": args})
	if !bytes.Contains(raw, []byte(`"jsonrpc":"2.0"`)) {
		t.Fatalf("tools/call response is not JSON-RPC: %s", raw)
	}
	return raw
}

func (c *mcpClient) callTool(t *testing.T, name string, args map[string]any) string {
	text, _ := c.callToolWithBytes(t, name, args)
	return text
}

func (c *mcpClient) callToolWithBytes(t *testing.T, name string, args map[string]any) (string, []byte) {
	t.Helper()
	raw := c.callToolBytes(t, name, args)
	var resp map[string]json.RawMessage
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatal(err, string(raw))
	}
	var result struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(resp["result"], &result); err != nil {
		t.Fatal(err, resp["result"])
	}
	if result.IsError {
		t.Fatalf("tool %s isError text=%s", name, result.Content)
	}
	if len(result.Content) == 0 {
		t.Fatalf("tool %s empty content", name)
	}
	return result.Content[0].Text, raw
}

func mcpFilePut(t *testing.T, mcp *mcpClient, path, leaseID string) string {
	t.Helper()
	text := mcp.callTool(t, "file_put", map[string]any{"path": path, "lease": leaseID, "resource": "echo"})
	var out struct {
		FileID string `json:"file_id"`
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil || out.FileID == "" {
		t.Fatalf("file_put response=%s decode=%v", text, err)
	}
	return out.FileID
}

func TestE2EMCPAcquireCallRelease(t *testing.T) {
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	if admin == "" {
		t.Fatal("empty admin token")
	}

	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", dir)
	addr := startAndWait(t, gw, "listening on ")
	gwURL := "http://" + addr

	agentRaw := runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "u1", "--resources", "mac1:echo,mac1:desktop", "--gateway", gwURL, "--token", admin)
	var agentOut struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(agentRaw, &agentOut); err != nil {
		t.Fatal(err, string(agentRaw))
	}
	devRaw := runCLI(t, aruBin, "admin", "device", "add", "--name", "mac1", "--gateway", gwURL, "--token", admin)
	var devOut struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(devRaw, &devOut); err != nil {
		t.Fatal(err, string(devRaw))
	}

	nodeDir := t.TempDir()
	nd := exec.Command(aruBin, "node", "run",
		"--gateway", gwURL, "--token", devOut.Token, "--device", "mac1",
		"--data-dir", nodeDir, "--enable-echo")
	startAndWait(t, nd, "connected boot_id=")
	waitCLIStatus(t, gwURL, admin, "mac1", "online")

	mcp := startMCP(t, gwURL, agentOut.Token)
	initResp := mcp.send(t, "initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "aru-e2e", "version": "0"},
	})
	if !bytes.Contains(initResp["result"], []byte(`"name":"aru"`)) {
		t.Fatalf("initialize=%s", initResp["result"])
	}
	mcp.notify(t, "notifications/initialized")

	listResp := mcp.send(t, "tools/list", map[string]any{})
	if !bytes.Contains(listResp["result"], []byte(`"name":"device_call"`)) {
		t.Fatalf("tools/list=%s", listResp["result"])
	}
	if bytes.Contains(listResp["result"], []byte(`"name":"admin_`)) {
		t.Fatalf("tools/list leaked admin: %s", listResp["result"])
	}

	params := `{"message":"hello-aru"}`
	leaseText := mcp.callTool(t, "lease_acquire", map[string]any{"device": "mac1", "resource": "echo"})
	var leaseOut struct {
		LeaseID string `json:"lease_id"`
	}
	if err := json.Unmarshal([]byte(leaseText), &leaseOut); err != nil {
		t.Fatal(err, leaseText)
	}
	if leaseOut.LeaseID == "" {
		t.Fatalf("empty lease_id body=%s", leaseText)
	}

	png := []byte("\x89PNG\r\n\x1a\n")
	imagePath, plainPath := filepath.Join(t.TempDir(), "image.png"), filepath.Join(t.TempDir(), "notes.txt")
	plain := []byte("file-get non-image payload")
	if err := os.WriteFile(imagePath, png, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plainPath, plain, 0o600); err != nil {
		t.Fatal(err)
	}
	imageID, plainID := mcpFilePut(t, mcp, imagePath, leaseOut.LeaseID), mcpFilePut(t, mcp, plainPath, leaseOut.LeaseID)
	imageResponse := mcp.callToolBytes(t, "file_get", map[string]any{"id": imageID})
	if !bytes.Contains(imageResponse, []byte(`"type":"image"`)) || !bytes.Contains(imageResponse, []byte(`"mimeType":"image/png"`)) || !bytes.Contains(imageResponse, []byte(`"data":"`+base64.StdEncoding.EncodeToString(png)+`"`)) {
		t.Fatalf("file_get image JSON-RPC response bytes=%s", imageResponse)
	}
	localPath, plainResponse := mcp.callToolWithBytes(t, "file_get", map[string]any{"id": plainID})
	if !bytes.Contains(plainResponse, []byte(localPath)) {
		t.Fatalf("file_get path absent from JSON-RPC bytes: %s", plainResponse)
	}
	if !filepath.IsAbs(localPath) || strings.Contains(filepath.ToSlash(localPath), "../") {
		t.Fatalf("unsafe file_get path %q", localPath)
	}
	got, err := os.ReadFile(localPath)
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("file_get disk bytes=%q want=%q err=%v", got, plain, err)
	}
	if err := os.Remove(localPath); err != nil {
		t.Fatal(err)
	}
	large := append(bytes.Clone(png), bytes.Repeat([]byte("x"), 5<<20)...)
	largePath := filepath.Join(t.TempDir(), "large.png")
	if err := os.WriteFile(largePath, large, 0o600); err != nil {
		t.Fatal(err)
	}
	largeID := mcpFilePut(t, mcp, largePath, leaseOut.LeaseID)
	largeLocal, largeResponse := mcp.callToolWithBytes(t, "file_get", map[string]any{"id": largeID})
	if !filepath.IsAbs(largeLocal) || !bytes.Contains(largeResponse, []byte(largeLocal)) {
		t.Fatalf("oversized image response=%s", largeResponse)
	}
	largeBytes, err := os.ReadFile(largeLocal)
	if err != nil || !bytes.Equal(largeBytes, large) {
		t.Fatalf("oversized image bytes=%d want=%d err=%v", len(largeBytes), len(large), err)
	}
	if err := os.Remove(largeLocal); err != nil {
		t.Fatal(err)
	}
	toolsText, toolsResponse := mcp.callToolWithBytes(t, "device_tools", map[string]any{"device": "mac1", "resource": "desktop"})
	var listed struct {
		Tools []struct {
			Name        string         `json:"name"`
			InputSchema map[string]any `json:"input_schema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal([]byte(toolsText), &listed); err != nil {
		t.Fatalf("device_tools text=%s: %v", toolsText, err)
	}
	byName := make(map[string]map[string]any, len(listed.Tools))
	for _, tool := range listed.Tools {
		byName[tool.Name] = tool.InputSchema
	}
	propertyType := func(tool, property string) any {
		properties, _ := byName[tool]["properties"].(map[string]any)
		field, _ := properties[property].(map[string]any)
		return field["type"]
	}
	if propertyType("snapshot", "window-id") != "string" || propertyType("set-value", "headed") != "boolean" {
		t.Fatalf("desktop schemas=%s", toolsText)
	}
	getSchema := byName["get"]
	getRequired, _ := getSchema["required"].([]any)
	hasRequiredRef := false
	for _, field := range getRequired {
		hasRequiredRef = hasRequiredRef || field == "ref"
	}
	if !hasRequiredRef {
		t.Fatalf("desktop get schema must require ref: %s", toolsText)
	}
	if !bytes.Contains(toolsResponse, []byte(`\"input_schema\"`)) {
		t.Fatalf("device_tools JSON-RPC response=%s", toolsResponse)
	}
	deniedTools := mcp.callToolBytes(t, "device_tools", map[string]any{"device": "mac1", "resource": "browser:work"})
	if !bytes.Contains(deniedTools, []byte(`"isError":true`)) || !bytes.Contains(deniedTools, []byte("UNAUTHORIZED")) {
		t.Fatalf("device_tools exposed unauthorized resource: %s", deniedTools)
	}
	outDir := filepath.Join(t.TempDir(), "evidence")
	evidenceResponse := mcp.callToolBytes(t, "evidence_export", map[string]any{"lease": leaseOut.LeaseID, "out": outDir})
	if !bytes.Contains(evidenceResponse, []byte(`\"lease\":\"`+leaseOut.LeaseID+`\"`)) {
		t.Fatalf("evidence_export response=%s", evidenceResponse)
	}
	if _, err := os.Stat(filepath.Join(outDir, "evidence.json")); err != nil {
		t.Fatalf("evidence not written: %v", err)
	}

	callText := mcp.callTool(t, "device_call", map[string]any{
		"lease":    leaseOut.LeaseID,
		"resource": "echo",
		"tool":     "echo",
		"params":   json.RawMessage(params),
		"call_id":  "c_mcp_e2e_1",
	})
	var callOut struct {
		Status string          `json:"status"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal([]byte(callText), &callOut); err != nil {
		t.Fatal(err, callText)
	}
	if callOut.Status != "SUCCEEDED" {
		t.Fatalf("status=%s body=%s", callOut.Status, callText)
	}
	var echoed struct {
		Tool   string          `json:"tool"`
		Params json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(callOut.Result, &echoed); err != nil {
		t.Fatal(err, string(callOut.Result))
	}
	if echoed.Tool != "echo" {
		t.Fatalf("tool=%s", echoed.Tool)
	}
	if !bytes.Equal(echoed.Params, []byte(params)) {
		t.Fatalf("params bytes want %s got %s", params, echoed.Params)
	}

	logb, err := os.ReadFile(filepath.Join(nodeDir, "echo-invocations.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(logb, []byte(`"tool":"echo"`)) || !bytes.Contains(logb, []byte(params)) {
		t.Fatalf("invocation log=%s", logb)
	}

	_ = mcp.callTool(t, "lease_release", map[string]any{"lease": leaseOut.LeaseID})
	// 归还走回收序列，draining 视为暂时被占：--wait 排队，回收完成后授予。
	againText := mcp.callTool(t, "lease_acquire", map[string]any{
		"device": "mac1", "resource": "echo", "wait": "60s",
	})
	var againOut struct {
		LeaseID string `json:"lease_id"`
	}
	if err := json.Unmarshal([]byte(againText), &againOut); err != nil {
		t.Fatal(err, againText)
	}
	if againOut.LeaseID == "" || againOut.LeaseID == leaseOut.LeaseID {
		t.Fatalf("expected new lease, got %s", againOut.LeaseID)
	}
}

// MCP device_exec uses a real stdio process, gateway and node; it returns a call ID before completion.
func TestE2EMCPDeviceExecLongCall(t *testing.T) {
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", dir)
	addr := startAndWait(t, gw, "listening on ")
	gwURL := "http://" + addr

	agentRaw := runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "u1",
		"--resources", "mac1:desktop,mac1:exec", "--capabilities", "exec", "--gateway", gwURL, "--token", admin)
	var agentOut struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(agentRaw, &agentOut); err != nil {
		t.Fatal(err, string(agentRaw))
	}
	devRaw := runCLI(t, aruBin, "admin", "device", "add", "--name", "mac1", "--gateway", gwURL, "--token", admin)
	var devOut struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(devRaw, &devOut); err != nil {
		t.Fatal(err, string(devRaw))
	}
	nd := exec.Command(aruBin, "node", "run",
		"--gateway", gwURL, "--token", devOut.Token, "--device", "mac1",
		"--data-dir", t.TempDir(), "--allow-exec")
	startAndWait(t, nd, "connected boot_id=")
	waitCLIStatus(t, gwURL, admin, "mac1", "online")

	mcp := startMCP(t, gwURL, agentOut.Token)
	mcp.send(t, "initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "aru-e2e", "version": "0"},
	})
	mcp.notify(t, "notifications/initialized")

	execOut := mcp.callTool(t, "device_exec", map[string]any{
		"lease": acquireExecLease(t, gwURL, agentOut.Token),
		"argv":  []string{"sh", "-c", "echo MCP-LONG-CALL"},
	})
	var started struct {
		CallID string `json:"call_id"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal([]byte(execOut), &started); err != nil {
		t.Fatal(err, execOut)
	}
	if started.CallID == "" || started.Status != "RUNNING" {
		t.Fatalf("device_exec must return RUNNING with a call id, got %s", execOut)
	}
	// call_result 轮询到终态。
	deadline := time.Now().Add(15 * time.Second)
	for {
		res := mcp.callTool(t, "call_result", map[string]any{"id": started.CallID})
		if strings.Contains(res, "SUCCEEDED") && strings.Contains(res, "MCP-LONG-CALL") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("call_result never terminal: %s", res)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
