package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestDesktopHealthFailureKeepsBrowserUsable(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", dir)
	gwURL := "http://" + startAndWait(t, gw, "listening on ")
	agent := tokenJSON(t, runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "resource-gate",
		"--resources", "mac1:desktop:agent-desktop,mac1:exec,mac1:browser:webbridge:work,mac1:browser:webbridge:personal", "--gateway", gwURL, "--token", admin))
	device := tokenJSON(t, runCLI(t, aruBin, "admin", "device", "add", "--name", "mac1", "--platform", "macos", "--tag", "lab",
		"--gateway", gwURL, "--token", admin))

	fakeWebBridge := filepath.Join(t.TempDir(), "fake-webbridge")
	writeFakeWebBridge(t, fakeWebBridge)
	nodeDir := t.TempDir()
	capture := filepath.Join(t.TempDir(), "webbridge.jsonl")
	webbridgeConfig, err := json.Marshal(struct {
		Profiles []map[string]any `json:"profiles"`
	}{Profiles: []map[string]any{{"name": "work", "command": fakeWebBridge, "args": []string{"--addr", "127.0.0.1:{port}", "--capture", capture}}, {"name": "personal", "command": fakeWebBridge, "args": []string{"--addr", "127.0.0.1:{port}", "--capture", capture + ".personal"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nodeDir, "webbridge.json"), webbridgeConfig, 0o600); err != nil {
		t.Fatal(err)
	}
	// 本测试验证「桌面健康失败只挡 desktop、浏览器照借」，与 -25211 去抖（#273）无关；
	// 使用普通 PERM_DENIED（形状同 cmd/aru/request_permissions_e2e_test.go），使恢复 online
	// 后的再次失败在下一次心跳立即降级，不进入需要 2 次心跳的去抖保留期。
	desktopBin := filepath.Join(t.TempDir(), "agent-desktop")
	failHealth := filepath.Join(t.TempDir(), "fail-desktop-health")
	desktopCapture := filepath.Join(t.TempDir(), "desktop-argv.log")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$ARU_DESKTOP_CAPTURE\"\nif [ -e \"$ARU_DESKTOP_HEALTH_FAILURE\" ]; then\n  printf '%s\\n' '{\"ok\":false,\"error\":{\"code\":\"PERM_DENIED\"}}'\n  exit 1\nelse\n  printf '%s\\n' '{\"data\":[{\"id\":\"window-1\",\"accessible\":true}]}'\nfi\n"
	if err := os.WriteFile(desktopBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(failHealth, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	nodeCmd := exec.Command(aruBin, "node", "run", "--gateway", gwURL, "--token", device.Token,
		"--device", "mac1", "--data-dir", nodeDir, "--desktop-bin", desktopBin, "--allow-exec")
	nodeCmd.Env = append(os.Environ(), "ARU_DESKTOP_CAPTURE="+desktopCapture, "ARU_DESKTOP_HEALTH_FAILURE="+failHealth)
	nodeCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	nodeCmd.Stdout, nodeCmd.Stderr = os.Stdout, os.Stderr
	if err := nodeCmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if nodeCmd.Process != nil {
			_ = syscall.Kill(-nodeCmd.Process.Pid, syscall.SIGKILL)
			_, _ = nodeCmd.Process.Wait()
		}
	})
	waitCLIStatus(t, gwURL, admin, "mac1", "online")
	waitWebBridgeResourceState(t, gwURL, admin, "mac1", "desktop:agent-desktop", "tool_unavailable")
	waitWebBridgeResourceState(t, gwURL, admin, "mac1", "browser:webbridge:work", "")
	var status struct {
		Devices []struct {
			Name      string                                     `json:"name"`
			Status    string                                     `json:"status"`
			Resources []struct{ Resource, State, Reason string } `json:"resources"`
		} `json:"devices"`
	}
	statusRaw := runCLI(t, aruBin, "status", "--gateway", gwURL, "--token", admin)
	if err := json.Unmarshal(statusRaw, &status); err != nil {
		t.Fatalf("decode aru status %s: %v", statusRaw, err)
	}
	if len(status.Devices) != 1 || status.Devices[0].Name != "mac1" || status.Devices[0].Status != "online" {
		t.Fatalf("aru status device = %+v, want online", status.Devices)
	}
	foundDesktop := false
	for _, item := range status.Devices[0].Resources {
		if item.Resource == "desktop:agent-desktop" {
			foundDesktop = item.State == "tool_unavailable" && item.Reason != ""
		}
	}
	if !foundDesktop {
		t.Fatalf("aru status lacks a desktop-specific failure: %s", statusRaw)
	}

	browserLease, _ := selectorE2ELease(t, gwURL, agent.Token, "--device", "mac1", "--browser", "webbridge:work")
	browserCall := runCLI(t, aruBin, "call", "--lease", browserLease, "--resource", "browser:webbridge:work", "--tool", "snapshot",
		"--params", `{}`, "--call-id", "c_resource_gate_browser",
		"--gateway", gwURL, "--token", agent.Token)
	if !strings.Contains(string(browserCall), `"status":"SUCCEEDED"`) {
		t.Fatalf("browser call failed while agent-desktop was unready: %s", browserCall)
	}
	var sent []struct {
		Action  string         `json:"action"`
		Session string         `json:"session"`
		Args    map[string]any `json:"args"`
	}
	captureBytes, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(captureBytes)), "\n") {
		var request struct {
			Action  string         `json:"action"`
			Session string         `json:"session"`
			Args    map[string]any `json:"args"`
		}
		if err := json.Unmarshal([]byte(line), &request); err != nil {
			t.Fatalf("decode actual WebBridge request %q: %v", line, err)
		}
		sent = append(sent, request)
	}
	if len(sent) != 1 || sent[0].Action != "snapshot" || sent[0].Session != bareLeaseID(browserLease)+":work" || len(sent[0].Args) != 0 {
		t.Fatalf("actual WebBridge request = %+v; want snapshot payload with bound work session", sent)
	}
	runCLI(t, aruBin, "lease", "extend", "--lease", browserLease, "--ttl", "1m", "--gateway", gwURL, "--token", agent.Token)
	output, err := captureCLI(t, aruBin, "lease", "extend", "--lease", browserLease, "--add", "desktop:agent-desktop", "--gateway", gwURL, "--token", agent.Token)
	if err == nil || !strings.Contains(string(output), "DEVICE_UNAVAILABLE") {
		t.Fatalf("browser lease extend --add unready desktop output=%s error=%v, want DEVICE_UNAVAILABLE", output, err)
	}

	// A mixed request must still be denied if it includes the unready resource.
	for _, args := range [][]string{{"--desktop"}, {"--desktop", "--resource", "exec"}, {"--desktop", "--browser", "webbridge:work"}} {
		acquireArgs := append([]string{"lease", "acquire", "--holder", "aru-test", "--device", "mac1"}, args...)
		acquireArgs = append(acquireArgs, "--gateway", gwURL, "--token", agent.Token)
		output, err := captureCLI(t, aruBin, acquireArgs...)
		if err == nil {
			t.Fatalf("unready desktop was granted in request %v", args)
		}
		if !strings.Contains(string(output), "DEVICE_UNAVAILABLE") {
			t.Fatalf("resource request %v output = %s, want DEVICE_UNAVAILABLE", args, output)
		}
	}
	selectorLease, _ := selectorE2ELease(t, gwURL, agent.Token, "--platform", "macos", "--browser", "webbridge:personal")
	runCLI(t, aruBin, "lease", "release", "--lease", selectorLease, "--gateway", gwURL, "--token", agent.Token)
	waitWebBridgeResourceState(t, gwURL, admin, "mac1", "browser:webbridge:personal", "")
	tagLease, _ := selectorE2ELease(t, gwURL, agent.Token, "--tag", "lab", "--browser", "webbridge:personal", "--wait", "10s")
	runCLI(t, aruBin, "lease", "renew", "--lease", browserLease, "--gateway", gwURL, "--token", agent.Token)
	runCLI(t, aruBin, "lease", "release", "--lease", tagLease, "--gateway", gwURL, "--token", agent.Token)

	if err := os.Remove(failHealth); err != nil {
		t.Fatal(err)
	}
	waitWebBridgeResourceState(t, gwURL, admin, "mac1", "desktop:agent-desktop", "")
	leaseRaw := runCLI(t, aruBin, "lease", "get", "--lease", browserLease, "--gateway", gwURL, "--token", agent.Token)
	if !strings.Contains(string(leaseRaw), `"browser:webbridge:work"`) {
		t.Fatalf("browser lease disappeared during desktop recovery: %s", leaseRaw)
	}
	if err := os.WriteFile(failHealth, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitWebBridgeResourceState(t, gwURL, admin, "mac1", "desktop:agent-desktop", "tool_unavailable")
	browserCall = runCLI(t, aruBin, "call", "--lease", browserLease, "--resource", "browser:webbridge:work", "--tool", "snapshot",
		"--params", `{}`, "--call-id", "c_resource_gate_browser_after_transition",
		"--gateway", gwURL, "--token", agent.Token)
	if !strings.Contains(string(browserCall), `"status":"SUCCEEDED"`) {
		t.Fatalf("existing browser lease failed after desktop readiness changed: %s", browserCall)
	}
	argv, err := os.ReadFile(desktopCapture)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(argv), "list-windows") {
		t.Fatalf("fake agent-desktop did not receive list-windows probe argv: %s", argv)
	}
	runCLI(t, aruBin, "lease", "release", "--lease", browserLease, "--gateway", gwURL, "--token", agent.Token)
}
