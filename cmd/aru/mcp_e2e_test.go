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
)

type mcpClient struct {
	cmd    *exec.Cmd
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
	return &mcpClient{cmd: cmd, stdin: stdin, stdout: sc}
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
	var initOut struct {
		Result struct {
			ProtocolVersion string `json:"protocolVersion"`
			ServerInfo      struct {
				Name string `json:"name"`
			} `json:"serverInfo"`
		} `json:"result"`
	}
	if err := json.Unmarshal(mustJSON(t, initResp), &initOut); err != nil {
		t.Fatal(err)
	}
	if initOut.Result.ProtocolVersion != "2024-11-05" || initOut.Result.ServerInfo.Name != "aru" {
		t.Fatalf("initialize=%+v", initOut.Result)
	}
	mcp.notify(t, "notifications/initialized")

	listResp := mcp.send(t, "tools/list", map[string]any{})
	var list struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(mustJSON(t, listResp), &list); err != nil {
		t.Fatal(err)
	}
	listed := map[string]bool{}
	for _, tool := range list.Result.Tools {
		listed[tool.Name] = true
	}
	for _, name := range []string{"lease_acquire", "lease_release", "device_call", "device_status"} {
		if !listed[name] {
			t.Fatalf("tools/list missing %s: %v", name, listed)
		}
	}
	if listed["mcp"] {
		t.Fatal("tools/list must not include mcp")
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
	againText := mcp.callTool(t, "lease_acquire", map[string]any{"device": "mac1", "resource": "echo"})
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

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
