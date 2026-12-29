package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestCuaDesktopCoexistE2E(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	admin := string(bytes.TrimSpace(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	if admin == "" {
		t.Fatal("empty admin token")
	}
	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", dir)
	gwURL, queuedCount := startGatewayCounting(t, gw)

	both := "mac1:desktop:agent-desktop,mac1:desktop:cua,mac1:browser:webbridge:work,mac1:exec"
	agentA := mustAgentToken(t, gwURL, admin, "u1", both, "exec")
	agentB := mustAgentToken(t, gwURL, admin, "u2", both, "exec")
	agentDesktopToken := mustAgentToken(t, gwURL, admin, "u3", "mac1:desktop:agent-desktop", "")
	devTok := mustDeviceToken(t, gwURL, admin, "mac1")

	fakeDir := t.TempDir()
	desktopBin := filepath.Join(fakeDir, "agent-desktop")
	cuaBin := filepath.Join(fakeDir, "cua-driver")
	if err := os.WriteFile(desktopBin, []byte("#!/bin/sh\n"+
		"if [ \"$1\" = \"list-windows\" ]; then echo '{\"command\":\"list-windows\",\"data\":[{\"id\":\"1\",\"title\":\"t\",\"app_name\":\"a\",\"pid\":1,\"bounds\":{},\"is_focused\":false,\"visible\":true,\"accessible\":true,\"process_instance\":\"p\"}],\"ok\":true,\"version\":\"1.0.2\"}'; exit 0; fi\n"+
		"echo '{\"ok\":true}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cuaBin, []byte("#!/bin/sh\n"+
		"if [ \"$1\" = \"--version\" ]; then echo \"cua-driver 0.41.2 (fake)\"; exit 0; fi\n"+
		"if [ \"$1\" = permissions ] && [ \"$2\" = status ]; then echo 'Accessibility:    ✅ granted'; exit 0; fi\n"+
		"if [ \"$1\" != \"call\" ]; then echo unknown >&2; exit 64; fi\n"+
		"if [ \"$2\" = \"end_session\" ]; then echo '{\"active\":false}'; exit 0; fi\n"+
		"echo '{\"apps\":[],\"windows\":[]}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	nodeDir := t.TempDir()
	writeWebbridgeProfiles(t, nodeDir, "work")
	cuaCfg, err := json.Marshal(map[string]string{"bin": cuaBin, "version": "0.41.2"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nodeDir, "cua.json"), cuaCfg, 0o600); err != nil {
		t.Fatal(err)
	}
	nd := exec.Command(aruBin, "node", "run",
		"--gateway", gwURL, "--token", devTok, "--device", "mac1",
		"--data-dir", nodeDir, "--desktop-bin", desktopBin, "--allow-exec")
	startAndWait(t, nd, "connected boot_id=")
	waitCLIStatus(t, gwURL, admin, "mac1", "online")

	waitWebBridgeResourceState(t, gwURL, admin, "mac1", "browser:webbridge:work", "")
	assertAdapter(t, gwURL, agentA, "desktop:agent-desktop", "desktop")
	assertAdapter(t, gwURL, agentA, "desktop:cua", "cua")

	denied := runCLIErr(t, "UNAUTHORIZED", "lease", "acquire", "--holder", "aru-test", "--device", "mac1",
		"--resource", "desktop:cua", "--gateway", gwURL, "--token", agentDesktopToken)
	if !bytes.Contains(denied, []byte("UNAUTHORIZED")) {
		t.Fatalf("token without desktop:cua: %s", denied)
	}

	execLease := acquireResource(t, gwURL, agentA, "desktop:cua,exec")
	execOut := runCLI(t, aruBin, "exec", "--lease", execLease, "--gateway", gwURL, "--token", agentA, "--", "true")
	if !bytes.Contains(execOut, []byte(`"status":"SUCCEEDED"`)) && !bytes.Contains(execOut, []byte("SUCCEEDED")) {
		t.Fatalf("exec with desktop:cua: %s", execOut)
	}
	runCLI(t, aruBin, "lease", "release", "--lease", execLease, "--gateway", gwURL, "--token", agentA)
	// desktop:cua 回收中会按桌面类互斥挡住 desktop，等到可再借再测互斥。
	leaseA := waitAvailableAgain(t, gwURL, agentA, "mac1", "desktop:agent-desktop")
	busy := runCLIErr(t, "BUSY", "lease", "acquire", "--holder", "aru-test", "--device", "mac1",
		"--resource", "desktop:cua", "--gateway", gwURL, "--token", agentB)
	if !bytes.Contains(busy, []byte("BUSY")) {
		t.Fatalf("desktop vs desktop:cua want BUSY, got %s", busy)
	}
	browserBusy := runCLIErr(t, "BUSY", "lease", "acquire", "--holder", "aru-test", "--device", "mac1",
		"--resource", "browser:webbridge:work", "--gateway", gwURL, "--token", agentB)
	if !bytes.Contains(browserBusy, []byte("BUSY")) {
		t.Fatalf("browser vs desktop want BUSY, got %s", browserBusy)
	}

	waitCh := make(chan []byte, 1)
	go func() {
		waitCh <- runCLI(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1",
			"--resource", "desktop:cua", "--wait", "20s", "--gateway", gwURL, "--token", agentB)
	}()
	waitQueuedCount(t, queuedCount, 1)
	runCLI(t, aruBin, "lease", "release", "--lease", leaseA, "--gateway", gwURL, "--token", agentA)
	var waitRaw []byte
	select {
	case waitRaw = <-waitCh:
	case <-time.After(20 * time.Second):
		t.Fatal("queued desktop:cua not granted after desktop released")
	}
	leaseB := leaseIDOf(t, waitRaw)

	busy2 := runCLIErr(t, "BUSY", "lease", "acquire", "--holder", "aru-test", "--device", "mac1",
		"--desktop", "--gateway", gwURL, "--token", agentA)
	if !bytes.Contains(busy2, []byte("BUSY")) {
		t.Fatalf("desktop:cua vs desktop want BUSY, got %s", busy2)
	}
	runCLI(t, aruBin, "lease", "release", "--lease", leaseB, "--gateway", gwURL, "--token", agentB)
}

func assertAdapter(t *testing.T, gw, token, resource, want string) {
	t.Helper()
	raw := runCLI(t, aruBin, "device", "tools", "--device", "mac1", "--resource", resource,
		"--gateway", gw, "--token", token)
	var out struct {
		Adapter string `json:"adapter"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err, string(raw))
	}
	if out.Adapter != want {
		t.Fatalf("resource %s adapter=%s body=%s", resource, out.Adapter, raw)
	}
}

func acquireResource(t *testing.T, gw, token, resource string) string {
	t.Helper()
	raw := runCLI(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--resource", resource,
		"--gateway", gw, "--token", token)
	return leaseIDOf(t, raw)
}

func leaseIDOf(t *testing.T, raw []byte) string {
	t.Helper()
	var out struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.LeaseID == "" {
		t.Fatal(err, string(raw))
	}
	return out.LeaseID
}
