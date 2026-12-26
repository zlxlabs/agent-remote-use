package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestDesktopE2EArgvSession(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	if admin == "" {
		t.Fatal("empty admin token")
	}

	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", dir)
	addr := startAndWait(t, gw, "listening on ")
	gwURL := "http://" + addr

	agentRaw := runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "u1", "--resources", "mac1:desktop:agent-desktop", "--gateway", gwURL, "--token", admin)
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

	fakeDir := t.TempDir()
	fakeBin := filepath.Join(fakeDir, "agent-desktop")
	argvFile := filepath.Join(fakeDir, "argv.bin")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"set-value\" ]; then printf '%s\\0' \"$@\" > \"" + argvFile + "\"; fi\n" +
		"if [ \"$1\" = \"screenshot\" ]; then for arg in \"$@\"; do output_path=\"$arg\"; done; fi\n" +
		"command_name=$1; shift; while [ $# -gt 0 ]; do arg=$1; shift; [ \"$arg\" = \"--\" ] && break; case \"$command_name:$arg\" in *:--session|list-windows:--app|snapshot:--window-id|snapshot:--app|snapshot:--max-depth|screenshot:--window-id|screenshot:--app|get:--property|press:--app|press:--window-id) [ $# -gt 0 ] || exit 1; shift ;; snapshot:-i|click:--headed|type:--headed|set-value:--headed|press:--headed) ;; *:-*) echo \"unknown option $arg for $command_name\" >&2; exit 1 ;; esac; done\n" +
		"if [ \"$command_name\" = \"snapshot\" ]; then echo '{\"ok\":false,\"code\":\"UPSTREAM_DEAD\",\"reason\":\"backend crashed on startup\"}' >&2; exit 3; fi\n" +
		"if [ \"$command_name\" = \"screenshot\" ]; then printf '%s' 'SYNTHETIC-PNG-BYTES' > \"$output_path\"; printf '{\"command\":\"screenshot\",\"data\":{\"format\":\"png\",\"height\":1,\"path\":\"%s\",\"scale_factor\":1,\"width\":1},\"ok\":true,\"version\":\"1.0.2\"}\\n' \"$output_path\"; exit 0; fi\n" +
		"echo '{\"command\":\"list-windows\",\"data\":[{\"id\":\"1\",\"title\":\"Synthetic title\",\"app_name\":\"Synthetic app\",\"pid\":1,\"bounds\":{},\"is_focused\":false,\"visible\":true,\"accessible\":true,\"process_instance\":\"synthetic-process\"}],\"ok\":true,\"version\":\"1.0.2\"}'\n"
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := exec.Command(fakeBin, "click", "--ref", "@snapshot:e1").Run(); err == nil {
		t.Fatal("fake agent-desktop accepted undeclared --ref option")
	} else if exitErr, ok := err.(*exec.ExitError); !ok || exitErr.ExitCode() != 1 {
		t.Fatalf("fake agent-desktop error = %v, want exit 1", err)
	}

	nodeDir := t.TempDir()
	nd := exec.Command(aruBin, "node", "run",
		"--gateway", gwURL, "--token", devOut.Token, "--device", "mac1",
		"--data-dir", nodeDir, "--desktop-bin", fakeBin)
	startAndWait(t, nd, "connected boot_id=")
	waitCLIStatus(t, gwURL, admin, "mac1", "online")

	val := "a&b\"c中文"
	params, err := json.Marshal(map[string]string{"ref": "@snapshot:e1", "value": val})
	if err != nil {
		t.Fatal(err)
	}
	leaseRaw := runCLI(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--resource", "desktop:agent-desktop", "--gateway", gwURL, "--token", agentOut.Token)
	var leaseOut struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(leaseRaw, &leaseOut); err != nil {
		t.Fatal(err, string(leaseRaw))
	}

	sessionCall := runCLI(t, aruBin, "call",
		"--lease", leaseOut.LeaseID, "--resource", "desktop:agent-desktop", "--tool", "set-value",
		"--params", `{"session":"stolen","value":"x"}`, "--call-id", "c_desktop_session",
		"--gateway", gwURL, "--token", agentOut.Token)
	var sessionOut struct {
		Status string `json:"status"`
		Error  string `json:"error"`
	}
	if err := json.Unmarshal(sessionCall, &sessionOut); err != nil {
		t.Fatal(err, string(sessionCall))
	}
	if sessionOut.Status == "SUCCEEDED" || !strings.HasPrefix(sessionOut.Error, "BAD_REQUEST") {
		t.Fatalf("agent session should be rejected: %s", sessionCall)
	}

	callRaw := runCLI(t, aruBin, "call",
		"--lease", leaseOut.LeaseID, "--resource", "desktop:agent-desktop", "--tool", "set-value",
		"--params", string(params), "--call-id", "c_desktop_1",
		"--gateway", gwURL, "--token", agentOut.Token)
	var callOut struct {
		Status string          `json:"status"`
		Result json.RawMessage `json:"result"`
		Error  string          `json:"error"`
	}
	if err := json.Unmarshal(callRaw, &callOut); err != nil {
		t.Fatal(err, string(callRaw))
	}
	if callOut.Status != "SUCCEEDED" {
		t.Fatalf("status=%s body=%s", callOut.Status, callRaw)
	}

	screenshotRaw := runCLI(t, aruBin, "call",
		"--lease", leaseOut.LeaseID, "--resource", "desktop:agent-desktop", "--tool", "screenshot",
		"--params", `{"window-id":"1"}`, "--call-id", "c_desktop_screenshot",
		"--gateway", gwURL, "--token", agentOut.Token)
	var screenshotOut struct {
		Status string          `json:"status"`
		Error  string          `json:"error"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(screenshotRaw, &screenshotOut); err != nil {
		t.Fatal(err, string(screenshotRaw))
	}
	if screenshotOut.Status != "SUCCEEDED" {
		t.Fatalf("screenshot status=%s error=%s body=%s", screenshotOut.Status, screenshotOut.Error, screenshotRaw)
	}
	var screenshotResult struct {
		Data struct {
			Path string `json:"path"`
		} `json:"data"`
	}
	if err := json.Unmarshal(screenshotOut.Result, &screenshotResult); err != nil {
		t.Fatal(err, string(screenshotOut.Result))
	}
	fileID := screenshotResult.Data.Path
	if !strings.HasPrefix(fileID, "f_") {
		t.Fatalf("screenshot data.path = %q, want returned file ID", fileID)
	}
	downloadPath := filepath.Join(t.TempDir(), "screenshot.png")
	runCLI(t, aruBin, "file", "get", fileID, "--out", downloadPath, "--lease", leaseOut.LeaseID, "--gateway", gwURL, "--token", agentOut.Token)
	downloaded, err := os.ReadFile(downloadPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(downloaded) != "SYNTHETIC-PNG-BYTES" {
		t.Fatalf("downloaded screenshot = %q", downloaded)
	}

	// 上游非零退出：结构化错误原文（含 stderr 内容）经 aru call 原样返回调用方。
	// Health 只探 list-windows/screenshot，快照失败不影响节点可用性。
	failRaw := runCLI(t, aruBin, "call",
		"--lease", leaseOut.LeaseID, "--resource", "desktop:agent-desktop", "--tool", "snapshot",
		"--params", `{"window-id":"1"}`, "--call-id", "c_desktop_fail",
		"--gateway", gwURL, "--token", agentOut.Token)
	var failOut struct {
		Status string `json:"status"`
		Error  string `json:"error"`
	}
	if err := json.Unmarshal(failRaw, &failOut); err != nil {
		t.Fatal(err, string(failRaw))
	}
	if failOut.Status != "FAILED" {
		t.Fatalf("upstream failure should be FAILED: %s", string(failRaw))
	}
	if !strings.HasPrefix(failOut.Error, "INTERNAL") ||
		!strings.Contains(failOut.Error, "exit status 3") ||
		!strings.Contains(failOut.Error, "backend crashed on startup") {
		t.Fatalf("upstream output lost: %s", string(failRaw))
	}

	raw, err := os.ReadFile(argvFile)
	if err != nil {
		t.Fatal(err)
	}
	argv := splitNull(raw)
	if !containsPair(argv, "--session", strings.SplitN(leaseOut.LeaseID, ".", 2)[0]) {
		t.Fatalf("session argv=%q lease=%s", argv, leaseOut.LeaseID)
	}
	if !containsArg(argv, val) {
		t.Fatalf("value bytes missing in argv=%q want %q", argv, val)
	}

	traceOut, err := exec.Command(aruBin, "call",
		"--lease", leaseOut.LeaseID, "--resource", "desktop:agent-desktop", "--tool", "set-value",
		"--params", `{"trace":"/tmp/x","value":"z"}`, "--call-id", "c_desktop_trace",
		"--gateway", gwURL, "--token", agentOut.Token).CombinedOutput()
	if err != nil {
		// CLI may exit 1 if gateway returns error JSON without status 200; still parse
	}
	if bytes.Contains(traceOut, []byte(`"status":"SUCCEEDED"`)) {
		t.Fatalf("trace should be rejected: %s", traceOut)
	}
}

func TestNodeDoctorCLI(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	bin := filepath.Join(dir, "agent-desktop")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho PERM_DENIED\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(aruBin, "node", "doctor", "--desktop-bin", bin).CombinedOutput()
	if err == nil {
		t.Fatalf("doctor should fail: %s", out)
	}
	if !bytes.Contains(out, []byte(bin)) && !bytes.Contains(out, []byte("agent-desktop")) {
		t.Fatalf("doctor must print resolved path: %s", out)
	}
	if !bytes.Contains(out, []byte("permission_missing")) {
		t.Fatalf("doctor must report permission_missing: %s", out)
	}
}

func splitNull(b []byte) []string {
	parts := bytes.Split(b, []byte{0})
	var out []string
	for _, p := range parts {
		if len(p) == 0 {
			continue
		}
		out = append(out, string(p))
	}
	return out
}

func containsPair(argv []string, k, v string) bool {
	for i := 0; i+1 < len(argv); i++ {
		if argv[i] == k && argv[i+1] == v {
			return true
		}
	}
	return false
}

func containsArg(argv []string, v string) bool {
	for _, a := range argv {
		if a == v {
			return true
		}
	}
	return false
}
