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
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	if admin == "" {
		t.Fatal("empty admin token")
	}

	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", dir)
	addr := startAndWait(t, gw, "listening on ")
	gwURL := "http://" + addr

	agentRaw := runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "u1", "--resources", "mac1:desktop", "--gateway", gwURL, "--token", admin)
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
		"if [ \"$1\" = \"set-value\" ]; then\n" +
		"  printf '%s\\0' \"$@\" > \"" + argvFile + "\"\n" +
		"fi\n" +
		"echo '{\"ok\":true}'\n"
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	nodeDir := t.TempDir()
	nd := exec.Command(aruBin, "node", "run",
		"--gateway", gwURL, "--token", devOut.Token, "--device", "mac1",
		"--data-dir", nodeDir, "--desktop-bin", fakeBin)
	startAndWait(t, nd, "connected boot_id=")
	waitCLIStatus(t, gwURL, admin, "mac1", "online")

	val := "a&b\"c中文"
	params, err := json.Marshal(map[string]string{"value": val, "window-id": "1"})
	if err != nil {
		t.Fatal(err)
	}
	leaseRaw := runCLI(t, aruBin, "lease", "acquire", "--device", "mac1", "--resource", "desktop", "--gateway", gwURL, "--token", agentOut.Token)
	var leaseOut struct {
		LeaseID string `json:"lease_id"`
	}
	if err := json.Unmarshal(leaseRaw, &leaseOut); err != nil {
		t.Fatal(err, string(leaseRaw))
	}

	sessionCall := runCLI(t, aruBin, "call",
		"--lease", leaseOut.LeaseID, "--resource", "desktop", "--tool", "set-value",
		"--params", `{"session":"stolen","value":"x"}`, "--call-id", "c_desktop_session",
		"--gateway", gwURL, "--token", agentOut.Token)
	var sessionOut struct {
		Status string `json:"status"`
		Error  string `json:"error"`
	}
	if err := json.Unmarshal(sessionCall, &sessionOut); err != nil {
		t.Fatal(err, string(sessionCall))
	}
	if sessionOut.Status == "SUCCEEDED" || sessionOut.Error != "BAD_REQUEST" {
		t.Fatalf("agent session should be rejected: %s", sessionCall)
	}

	callRaw := runCLI(t, aruBin, "call",
		"--lease", leaseOut.LeaseID, "--resource", "desktop", "--tool", "set-value",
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

	raw, err := os.ReadFile(argvFile)
	if err != nil {
		t.Fatal(err)
	}
	argv := splitNull(raw)
	if !containsPair(argv, "--session", leaseOut.LeaseID) {
		t.Fatalf("session argv=%q lease=%s", argv, leaseOut.LeaseID)
	}
	if !containsArg(argv, val) {
		t.Fatalf("value bytes missing in argv=%q want %q", argv, val)
	}

	traceOut, err := exec.Command(aruBin, "call",
		"--lease", leaseOut.LeaseID, "--resource", "desktop", "--tool", "set-value",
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
