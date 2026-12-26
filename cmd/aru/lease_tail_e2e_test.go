package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func runCLIEnv(t *testing.T, extra []string, args ...string) []byte {
	t.Helper()
	cmd := exec.Command(aruBin, args...)
	cmd.Env = append(os.Environ(), extra...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s env=%v: %v\n%s", aruBin, strings.Join(args, " "), extra, err, out)
	}
	return out
}

func runCLIEnvErr(t *testing.T, extra []string, want string, args ...string) []byte {
	t.Helper()
	cmd := exec.Command(aruBin, args...)
	cmd.Env = append(os.Environ(), extra...)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected failure containing %q, got success: %s", want, out)
	}
	if !bytes.Contains(out, []byte(want)) {
		t.Fatalf("want %q in output, got: %s", want, out)
	}
	return out
}

// TestE2EARULeaseDefault 是卡面 E2E-Assertion：真实 CLI 设置 ARU_LEASE 后
// 不传 --lease 调用，再归还。显式 --lease 优先于环境变量。
func TestE2EARULeaseDefault(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", dir)
	addr := startAndWait(t, gw, "listening on ")
	gwURL := "http://" + addr

	agent := tokenJSON(t, runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "u1",
		"--resources", "mac1:echo", "--gateway", gwURL, "--token", admin))
	dev := tokenJSON(t, runCLI(t, aruBin, "admin", "device", "add", "--name", "mac1", "--gateway", gwURL, "--token", admin))

	nodeDir := t.TempDir()
	nd := exec.Command(aruBin, "node", "run",
		"--gateway", gwURL, "--token", dev.Token, "--device", "mac1",
		"--data-dir", nodeDir, "--enable-echo")
	startAndWait(t, nd, "connected boot_id=")
	waitCLIStatus(t, gwURL, admin, "mac1", "online")

	leaseID := acquireLeaseID(t, gwURL, agent.Token, "--device", "mac1", "--resource", "echo")

	runCLIErr(t, "missing --lease", "call",
		"--resource", "echo", "--tool", "echo", "--params", `{"message":"no-env"}`,
		"--gateway", gwURL, "--token", agent.Token)

	params := `{"message":"from-aru-lease"}`
	callRaw := runCLIEnv(t, []string{"ARU_LEASE=" + leaseID}, "call",
		"--resource", "echo", "--tool", "echo",
		"--params", params, "--call-id", "c_aru_lease_1",
		"--gateway", gwURL, "--token", agent.Token)
	var callOut struct {
		Status string          `json:"status"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(callRaw, &callOut); err != nil {
		t.Fatal(err, string(callRaw))
	}
	if callOut.Status != "SUCCEEDED" {
		t.Fatalf("status=%s body=%s", callOut.Status, callRaw)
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

	runCLIEnvErr(t, []string{"ARU_LEASE=" + leaseID}, "UNAUTHORIZED", "call",
		"--lease", "l_not_this", "--resource", "echo", "--tool", "echo",
		"--params", `{"message":"explicit-wins"}`, "--call-id", "c_aru_lease_2",
		"--gateway", gwURL, "--token", agent.Token)

	_ = runCLIEnv(t, []string{"ARU_LEASE=" + leaseID}, "lease", "release",
		"--gateway", gwURL, "--token", agent.Token)
}

// TestE2EExtendTTLDoesNotRewriteBaseline：短 TTL 的 extend 之后调用续期仍按租约自身 TTL。
func TestE2EExtendTTLDoesNotRewriteBaseline(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", dir)
	addr := startAndWait(t, gw, "listening on ")
	gwURL := "http://" + addr

	agent := tokenJSON(t, runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "u1",
		"--resources", "mac1:echo", "--gateway", gwURL, "--token", admin))
	dev := tokenJSON(t, runCLI(t, aruBin, "admin", "device", "add", "--name", "mac1", "--gateway", gwURL, "--token", admin))

	nodeDir := t.TempDir()
	nd := exec.Command(aruBin, "node", "run",
		"--gateway", gwURL, "--token", dev.Token, "--device", "mac1",
		"--data-dir", nodeDir, "--enable-echo")
	startAndWait(t, nd, "connected boot_id=")
	waitCLIStatus(t, gwURL, admin, "mac1", "online")

	leaseID := acquireLeaseID(t, gwURL, agent.Token, "--device", "mac1", "--resource", "echo", "--ttl", "2m")

	extRaw := runCLI(t, aruBin, "lease", "extend", "--lease", leaseID, "--ttl", "30s",
		"--gateway", gwURL, "--token", agent.Token)
	var ext struct {
		TTL       int64 `json:"ttl_seconds"`
		ExpiresAt int64 `json:"expires_at"`
	}
	if err := json.Unmarshal(extRaw, &ext); err != nil {
		t.Fatal(err, string(extRaw))
	}
	if ext.TTL != 120 {
		t.Fatalf("extend rewrote ttl=%d", ext.TTL)
	}
	remaining := ext.ExpiresAt - time.Now().Unix()
	if remaining > 35 || remaining < 1 {
		t.Fatalf("extend remaining=%d want ~30s", remaining)
	}

	params := `{"message":"after-short-extend"}`
	callRaw := runCLI(t, aruBin, "call",
		"--lease", leaseID, "--resource", "echo", "--tool", "echo",
		"--params", params, "--call-id", "c_extend_ttl_1",
		"--gateway", gwURL, "--token", agent.Token)
	var callOut struct {
		Status string          `json:"status"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(callRaw, &callOut); err != nil {
		t.Fatal(err, string(callRaw))
	}
	if callOut.Status != "SUCCEEDED" {
		t.Fatalf("status=%s body=%s", callOut.Status, callRaw)
	}
	var echoed struct {
		Tool   string          `json:"tool"`
		Params json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(callOut.Result, &echoed); err != nil {
		t.Fatal(err, string(callOut.Result))
	}
	if echoed.Tool != "echo" || !bytes.Equal(echoed.Params, []byte(params)) {
		t.Fatalf("upstream body tool=%s params=%s", echoed.Tool, echoed.Params)
	}

	getRaw := runCLI(t, aruBin, "lease", "get", "--lease", leaseID, "--gateway", gwURL, "--token", agent.Token)
	var after struct {
		TTL       int64 `json:"ttl_seconds"`
		ExpiresAt int64 `json:"expires_at"`
	}
	if err := json.Unmarshal(getRaw, &after); err != nil {
		t.Fatal(err, string(getRaw))
	}
	if after.TTL != 120 {
		t.Fatalf("ttl after call=%d", after.TTL)
	}
	remaining = after.ExpiresAt - time.Now().Unix()
	if remaining < 100 {
		t.Fatalf("call renew remaining=%d want ~120s (lease ttl)", remaining)
	}

	logb, err := os.ReadFile(filepath.Join(nodeDir, "echo-invocations.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(logb, []byte(`"tool":"echo"`)) || !bytes.Contains(logb, []byte(params)) {
		t.Fatalf("invocation log=%s", logb)
	}

	_ = runCLI(t, aruBin, "lease", "release", "--lease", leaseID, "--gateway", gwURL, "--token", agent.Token)
}
