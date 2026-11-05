package main

import (
	"bufio"
	"bytes"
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

func (c *mcpClient) send(t *testing.T, method string, params any) map[string]json.RawMessage {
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
	var resp map[string]json.RawMessage
	if err := json.Unmarshal(c.stdout.Bytes(), &resp); err != nil {
		t.Fatal(err, c.stdout.Text())
	}
	if raw, ok := resp["error"]; ok && len(raw) > 0 && string(raw) != "null" {
		t.Fatalf("rpc error method=%s body=%s", method, c.stdout.Text())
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

func (c *mcpClient) callTool(t *testing.T, name string, args map[string]any) string {
	t.Helper()
	resp := c.send(t, "tools/call", map[string]any{"name": name, "arguments": args})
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
	return result.Content[0].Text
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

	agentRaw := runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "u1", "--resources", "mac1:echo", "--gateway", gwURL, "--token", admin)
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

// MCP 的 device_exec 长调用：真实 MCP 进程经网关和节点启动真实子进程，
// 立即返回调用 ID，call_result 轮询到终态。改坏 deviceExecMCP 的 wait=false
// 组装或 MCP 工具映射会红。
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
