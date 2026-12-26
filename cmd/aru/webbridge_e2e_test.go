package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestWebBridgeDaemonLossQuarantinesUntilAdminClear(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", dir)
	addr := startAndWait(t, gw, "listening on ")
	gwURL := "http://" + addr

	agentRaw := runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "webbridge-e2e",
		"--resources", "mac1:browser:webbridge:work,mac1:browser:webbridge:personal", "--gateway", gwURL, "--token", admin)
	var agent struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(agentRaw, &agent); err != nil {
		t.Fatal(err, string(agentRaw))
	}
	deviceRaw := runCLI(t, aruBin, "admin", "device", "add", "--name", "mac1", "--gateway", gwURL, "--token", admin)
	var device struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(deviceRaw, &device); err != nil {
		t.Fatal(err, string(deviceRaw))
	}

	fake := filepath.Join(t.TempDir(), "fake-webbridge")
	writeFakeWebBridge(t, fake)
	nodeDir := t.TempDir()
	captures := map[string]string{
		"work":     filepath.Join(t.TempDir(), "work.jsonl"),
		"personal": filepath.Join(t.TempDir(), "personal.jsonl"),
	}
	profiles := []struct {
		Name    string   `json:"name"`
		Port    int      `json:"port"`
		Command string   `json:"command"`
		Args    []string `json:"args"`
	}{
		{Name: "work", Command: fake, Args: []string{"--addr", "127.0.0.1:{port}", "--capture", captures["work"]}},
		{Name: "personal", Command: fake, Args: []string{"--addr", "127.0.0.1:{port}", "--capture", captures["personal"]}},
	}
	config, err := json.Marshal(struct {
		Profiles any `json:"profiles"`
	}{Profiles: profiles})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nodeDir, "webbridge.json"), config, 0o600); err != nil {
		t.Fatal(err)
	}

	node := exec.Command(aruBin, "node", "run", "--gateway", gwURL, "--token", device.Token,
		"--device", "mac1", "--data-dir", nodeDir)
	node.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	node.Stdout, node.Stderr = os.Stdout, os.Stderr
	if err := node.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if node.Process != nil {
			_ = syscall.Kill(-node.Process.Pid, syscall.SIGKILL)
			_, _ = node.Process.Wait()
		}
	})
	waitCLIStatus(t, gwURL, admin, "mac1", "online")

	leaseIDs := make(map[string]string)
	for _, profile := range []string{"work", "personal"} {
		waitWebBridgeResourceState(t, gwURL, admin, "mac1", "browser:webbridge:"+profile, "")
		leaseRaw := runCLI(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--browser", "webbridge:"+profile,
			"--gateway", gwURL, "--token", agent.Token)
		var lease struct {
			LeaseID string `json:"lease"`
		}
		if err := json.Unmarshal(leaseRaw, &lease); err != nil {
			t.Fatal(err, string(leaseRaw))
		}
		leaseIDs[profile] = lease.LeaseID
		content := []byte(profile + "-upload-content")
		src := filepath.Join(t.TempDir(), "upload.bin")
		if err := os.WriteFile(src, content, 0o600); err != nil {
			t.Fatal(err)
		}
		putRaw := runCLI(t, aruBin, "file", "put", src, "--lease", lease.LeaseID,
			"--resource", "browser:webbridge:"+profile, "--gateway", gwURL, "--token", agent.Token)
		var put struct {
			FileID string `json:"file_id"`
		}
		if err := json.Unmarshal(putRaw, &put); err != nil {
			t.Fatal(err, string(putRaw))
		}
		callRaw := runCLI(t, aruBin, "call", "--lease", lease.LeaseID,
			"--resource", "browser:webbridge:"+profile, "--tool", "upload",
			"--params", `{"selector":"#files","files":["aru-file:`+put.FileID+`"]}`, "--call-id", "c_webbridge_"+profile,
			"--gateway", gwURL, "--token", agent.Token)
		var call struct {
			Status string `json:"status"`
			Error  string `json:"error"`
		}
		if err := json.Unmarshal(callRaw, &call); err != nil {
			t.Fatal(err, string(callRaw))
		}
		if call.Status != "SUCCEEDED" {
			t.Fatalf("profile=%s call status=%s error=%s body=%s", profile, call.Status, call.Error, callRaw)
		}
		var received struct {
			Action  string `json:"action"`
			Session string `json:"session"`
			Args    struct {
				Selector string   `json:"selector"`
				Files    []string `json:"files"`
			} `json:"args"`
		}
		body, err := os.ReadFile(captures[profile])
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(string(body))), &received); err != nil {
			t.Fatalf("profile=%s actual POST /command body %s: %v", profile, body, err)
		}
		if received.Action != "upload" || received.Session != bareLeaseID(lease.LeaseID)+":"+profile || received.Args.Selector != "#files" {
			t.Fatalf("profile=%s producer payload action=%q selector=%q session=%q", profile, received.Action, received.Args.Selector, received.Session)
		}
		wantPath := filepath.Join(nodeDir, "leases", bareLeaseID(lease.LeaseID), "files", put.FileID, "upload.bin")
		if len(received.Args.Files) != 1 || received.Args.Files[0] != wantPath || !filepath.IsAbs(received.Args.Files[0]) {
			t.Fatalf("profile=%s producer upload paths=%q want [%q]", profile, received.Args.Files, wantPath)
		}
		got, err := os.ReadFile(received.Args.Files[0])
		if err != nil {
			t.Fatal(err)
		}
		gotSHA, wantSHA := sha256.Sum256(got), sha256.Sum256(content)
		if gotSHA != wantSHA {
			t.Fatalf("profile=%s received file SHA-256=%s want=%s", profile, hex.EncodeToString(gotSHA[:]), hex.EncodeToString(wantSHA[:]))
		}

		for _, bad := range []struct{ id, params string }{
			{"scalar", `{"selector":"#files","files":"aru-file:` + put.FileID + `"}`},
			{"missing_selector", `{"files":["aru-file:` + put.FileID + `"]}`},
		} {
			result := runCLI(t, aruBin, "call", "--lease", lease.LeaseID, "--resource", "browser:webbridge:"+profile, "--tool", "upload",
				"--params", bad.params, "--call-id", "c_webbridge_"+bad.id+"_"+profile, "--gateway", gwURL, "--token", agent.Token)
			if !strings.Contains(string(result), `"status":"FAILED"`) || !strings.Contains(string(result), "extension_error: upload: give attachments (attachment_ids from the <context> block) or files (absolute local paths)") {
				t.Fatalf("profile=%s malformed %s payload result=%s", profile, bad.id, result)
			}
		}
	}
	runCLI(t, aruBin, "lease", "release", "--lease", leaseIDs["personal"], "--gateway", gwURL, "--token", agent.Token)
	waitWebBridgeResourceState(t, gwURL, admin, "mac1", "browser:webbridge:personal", "")
	personalCapture, err := os.ReadFile(captures["personal"])
	if err != nil {
		t.Fatal(err)
	}
	closedSession := false
	for _, line := range strings.Split(strings.TrimSpace(string(personalCapture)), "\n") {
		var request struct {
			Action  string `json:"action"`
			Session string `json:"session"`
		}
		if json.Unmarshal([]byte(line), &request) == nil && request.Action == "close_session" && request.Session == bareLeaseID(leaseIDs["personal"])+":personal" {
			closedSession = true
		}
	}
	if !closedSession {
		t.Fatalf("release capture lacks close_session for %s: %s", bareLeaseID(leaseIDs["personal"]), personalCapture)
	}
	page, err := os.ReadFile(filepath.Join("..", "..", "testdata", "webbridge-upload.html"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(page), "crypto.subtle.digest('SHA-256'") || !strings.Contains(string(page), "file.size") {
		t.Fatal("project upload page must display file size and SHA-256")
	}

	workMeta := captures["work"] + ".env"
	oldPID := readFakeDaemonPID(t, workMeta)
	process, err := os.FindProcess(oldPID)
	if err != nil {
		t.Fatal(err)
	}
	if err := process.Kill(); err != nil {
		t.Fatal(err)
	}
	waitWebBridgeResourceState(t, gwURL, admin, "mac1", "browser:webbridge:work", "quarantined")
	lostLease := runExpectFail(t, aruBin, "call", "--lease", leaseIDs["work"], "--resource", "browser:webbridge:work",
		"--tool", "screenshot", "--params", `{}`, "--call-id", "c_webbridge_lost",
		"--gateway", gwURL, "--token", agent.Token)
	if !strings.Contains(string(lostLease), "LEASE_EXPIRED") {
		t.Fatalf("lost lease call must return LEASE_EXPIRED, got %s", lostLease)
	}
	waitWebBridgeReady(t, workMeta, oldPID)
	waitWebBridgeResourceState(t, gwURL, admin, "mac1", "browser:webbridge:work", "quarantined")
	waitWebBridgeResourceState(t, gwURL, admin, "mac1", "browser:webbridge:personal", "")

	clearRaw := runCLI(t, aruBin, "admin", "device", "clear", "--name", "mac1", "--gateway", gwURL, "--token", admin)
	if !strings.Contains(string(clearRaw), "browser:webbridge:work") {
		t.Fatalf("admin clear did not target quarantined profile: %s", clearRaw)
	}
	waitWebBridgeResourceState(t, gwURL, admin, "mac1", "browser:webbridge:work", "")
	newLease := waitAvailableAgain(t, gwURL, agent.Token, "mac1", "browser:webbridge:work")
	runCLI(t, aruBin, "lease", "release", "--lease", newLease, "--gateway", gwURL, "--token", agent.Token)
}

func TestWebBridgeDisconnectedExtensionDoesNotTakeNodeOffline(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gwURL := startGatewayProc(t, dir)
	agent := mustAgentToken(t, gwURL, admin, "webbridge-liveness", "mac1:browser:webbridge:work", "")
	device := mustDeviceToken(t, gwURL, admin, "mac1")
	fake := filepath.Join(t.TempDir(), "fake-webbridge")
	writeFakeWebBridge(t, fake)
	nodeDir, capture, state := t.TempDir(), filepath.Join(t.TempDir(), "requests.jsonl"), filepath.Join(t.TempDir(), "extension")
	screenshotPath := filepath.Join(t.TempDir(), "screenshot.png")
	if err := os.WriteFile(state, []byte("false"), 0o600); err != nil {
		t.Fatal(err)
	}
	config, err := json.Marshal(map[string]any{"profiles": []any{map[string]any{
		"name": "work", "command": fake, "args": []string{"--addr", "127.0.0.1:{port}", "--capture", capture, "--extension-state", state, "--fail-action", "snapshot", "--screenshot-path", screenshotPath},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nodeDir, "webbridge.json"), config, 0o600); err != nil {
		t.Fatal(err)
	}
	node := exec.Command(aruBin, "node", "run", "--gateway", gwURL, "--token", device, "--device", "mac1", "--data-dir", nodeDir)
	startAndWait(t, node, "connected boot_id=")
	waitCLIStatus(t, gwURL, admin, "mac1", "online")
	waitForCondition(t, "daemon reports the disconnected extension", func() bool {
		row, _ := adapterStartStatusRow(t, gwURL, admin, "browser:webbridge:work")
		return row["state"] == "tool_unavailable" && strings.Contains(fmt.Sprint(row["reason"]), "extension is not connected")
	})
	metadata, err := os.ReadFile(capture + ".env")
	if err != nil {
		t.Fatal(err)
	}
	var daemon struct {
		Port string `json:"port"`
	}
	if err := json.Unmarshal(metadata, &daemon); err != nil {
		t.Fatal(err)
	}
	badRequest, err := http.Post("http://127.0.0.1:"+daemon.Port+"/command", "application/json", strings.NewReader(`{"command":"screenshot","session":"legacy"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = badRequest.Body.Close()
	if badRequest.StatusCode != http.StatusBadRequest {
		t.Fatalf("fake WebBridge accepted legacy request shape: HTTP %d want 400", badRequest.StatusCode)
	}
	row, _ := adapterStartStatusRow(t, gwURL, admin, "browser:webbridge:work")
	if row["state"] != "tool_unavailable" || !strings.Contains(fmt.Sprint(row["reason"]), "extension is not connected") {
		t.Fatalf("offline startup resource row=%v", row)
	}
	runExpectFail(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--browser", "webbridge:work", "--gateway", gwURL, "--token", agent)
	if err := os.WriteFile(state, []byte("true"), 0o600); err != nil {
		t.Fatal(err)
	}
	waitWebBridgeResourceState(t, gwURL, admin, "mac1", "browser:webbridge:work", "")
	leaseRaw := runCLI(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--browser", "webbridge:work", "--gateway", gwURL, "--token", agent)
	var lease struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(leaseRaw, &lease); err != nil {
		t.Fatal(err, string(leaseRaw))
	}
	call := func(id, tool, params string) []byte {
		return runCLI(t, aruBin, "call", "--lease", lease.LeaseID, "--resource", "browser:webbridge:work", "--tool", tool, "--params", params, "--call-id", id, "--gateway", gwURL, "--token", agent)
	}
	if err := os.WriteFile(state, []byte("false"), 0o600); err != nil {
		t.Fatal(err)
	}
	waitWebBridgeResourceState(t, gwURL, admin, "mac1", "browser:webbridge:work", "tool_unavailable")
	var unavailable struct{ Status, Error string }
	if err := json.Unmarshal(call("c_disconnected", "screenshot", `{}`), &unavailable); err != nil || unavailable.Status != "FAILED" || !strings.Contains(unavailable.Error, "TOOL_UNAVAILABLE") || !strings.Contains(unavailable.Error, "extension is not connected") {
		t.Fatalf("disconnected call status=%q error=%q decode=%v", unavailable.Status, unavailable.Error, err)
	}
	if _, err := os.Stat(capture); !os.IsNotExist(err) {
		t.Fatalf("disconnected call reached upstream: %v", err)
	}
	if err := os.WriteFile(state, []byte("true"), 0o600); err != nil {
		t.Fatal(err)
	}
	var connected struct {
		Status string `json:"status"`
		Result struct {
			Data struct {
				Path string `json:"path"`
			} `json:"data"`
		} `json:"result"`
	}
	if err := json.Unmarshal(call("c_connected", "screenshot", `{}`), &connected); err != nil || connected.Status != "SUCCEEDED" || !strings.HasPrefix(connected.Result.Data.Path, "f_") {
		t.Fatalf("connected screenshot status=%q path=%q decode=%v", connected.Status, connected.Result.Data.Path, err)
	}
	body, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	var request struct {
		Action  string                     `json:"action"`
		Args    map[string]json.RawMessage `json:"args"`
		Session string                     `json:"session"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(body))), &request); err != nil || request.Action != "screenshot" || request.Args == nil || len(request.Args) != 0 || request.Session != bareLeaseID(lease.LeaseID)+":work" {
		t.Fatalf("actual POST /command payload=%s decode=%v", body, err)
	}
	var upstreamFailure struct{ Status, Error string }
	if err := json.Unmarshal(call("c_upstream_failure", "snapshot", `{}`), &upstreamFailure); err != nil || upstreamFailure.Status != "FAILED" || !strings.Contains(upstreamFailure.Error, "FAKE_UPSTREAM_FAILURE") || strings.Count(upstreamFailure.Error, "x") != 256 {
		t.Fatalf("upstream failure status=%q error=%q decode=%v", upstreamFailure.Status, upstreamFailure.Error, err)
	}
}

func waitWebBridgeResourceState(t *testing.T, gwURL, admin, device, resource, want string) {
	t.Helper()
	deadline := time.NewTimer(25 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		out, err := exec.Command(aruBin, "status", "--gateway", gwURL, "--token", admin).CombinedOutput()
		if err == nil {
			if want == "" && statusResourceAvailable(out, device, resource) {
				return
			}
			if want != "" {
				if state, found := statusResourceState(out, device, resource); found && state == want {
					return
				}
			}
		}
		select {
		case <-deadline.C:
			t.Fatalf("resource %s state never became %q", resource, want)
		case <-tick.C:
		}
	}
}

func readFakeDaemonPID(t *testing.T, metadataPath string) int {
	t.Helper()
	body, err := os.ReadFile(metadataPath)
	if err != nil {
		t.Fatal(err)
	}
	var metadata struct {
		PID string `json:"pid"`
	}
	if err := json.Unmarshal(body, &metadata); err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(metadata.PID)
	if err != nil || pid <= 0 {
		t.Fatalf("fake daemon pid=%q err=%v", metadata.PID, err)
	}
	return pid
}

func waitWebBridgeReady(t *testing.T, metadataPath string, oldPID int) {
	t.Helper()
	deadline := time.NewTimer(20 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	client := &http.Client{Timeout: time.Second}
	for {
		body, err := os.ReadFile(metadataPath)
		if err == nil {
			var metadata struct {
				PID  string `json:"pid"`
				Port string `json:"port"`
			}
			if json.Unmarshal(body, &metadata) == nil {
				pid, _ := strconv.Atoi(metadata.PID)
				if pid > 0 && pid != oldPID {
					resp, err := client.Get("http://127.0.0.1:" + metadata.Port + "/status")
					if err == nil {
						var status struct {
							ExtensionConnected bool `json:"extension_connected"`
						}
						decodeErr := json.NewDecoder(resp.Body).Decode(&status)
						_ = resp.Body.Close()
						if resp.StatusCode == http.StatusOK && decodeErr == nil && status.ExtensionConnected {
							return
						}
					}
				}
			}
		}
		select {
		case <-deadline.C:
			t.Fatal("WebBridge daemon did not restart and become healthy")
		case <-tick.C:
		}
	}
}

func TestWebBridgeOfflineUnsentLeaseReclaim(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gwURL := startGatewayProc(t, dir)
	agent := mustAgentToken(t, gwURL, admin, "webbridge-unsent", "mac1:browser:webbridge:work", "")
	device := mustDeviceToken(t, gwURL, admin, "mac1")
	fake := filepath.Join(t.TempDir(), "fake-webbridge")
	writeFakeWebBridge(t, fake)
	nodeDir := t.TempDir()
	capture := filepath.Join(t.TempDir(), "requests.jsonl")
	state := filepath.Join(t.TempDir(), "extension")
	if err := os.WriteFile(state, []byte("true"), 0o600); err != nil {
		t.Fatal(err)
	}
	config, err := json.Marshal(map[string]any{"profiles": []any{map[string]any{
		"name": "work", "command": fake, "args": []string{"--addr", "127.0.0.1:{port}", "--capture", capture, "--extension-state", state},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nodeDir, "webbridge.json"), config, 0o600); err != nil {
		t.Fatal(err)
	}
	node := exec.Command(aruBin, "node", "run", "--gateway", gwURL, "--token", device, "--device", "mac1", "--data-dir", nodeDir)
	startAndWait(t, node, "connected boot_id=")
	waitCLIStatus(t, gwURL, admin, "mac1", "online")
	waitWebBridgeResourceState(t, gwURL, admin, "mac1", "browser:webbridge:work", "")
	lease := acquireSlotLease(t, gwURL, agent, "webbridge:work")
	if err := os.WriteFile(state, []byte("false"), 0o600); err != nil {
		t.Fatal(err)
	}
	waitWebBridgeResourceState(t, gwURL, admin, "mac1", "browser:webbridge:work", "tool_unavailable")
	raw := runCLI(t, aruBin, "call", "--lease", lease, "--resource", "browser:webbridge:work", "--tool", "screenshot", "--params", `{}`, "--call-id", "c_unsent", "--gateway", gwURL, "--token", agent)
	var call struct{ Status, Error string }
	if err := json.Unmarshal(raw, &call); err != nil || call.Status != "FAILED" || !strings.Contains(call.Error, "extension is not connected") {
		t.Fatalf("offline call=%s err=%v", raw, err)
	}
	if _, err := os.Stat(capture); !os.IsNotExist(err) {
		t.Fatalf("offline command reached daemon: %v", err)
	}
	runCLI(t, aruBin, "lease", "release", "--lease", lease, "--gateway", gwURL, "--token", agent)
	// The state was already unavailable before release; wait for this lease's
	// reclaim to finish before reconnecting the extension.
	waitForCondition(t, "offline lease reclaim completed", func() bool {
		raw := runCLI(t, aruBin, "lease", "get", "--lease", lease, "--gateway", gwURL, "--token", agent)
		var result struct {
			ReleasedAt     int64 `json:"released_at"`
			ReclaimPending bool  `json:"reclaim_pending"`
		}
		if err := json.Unmarshal(raw, &result); err != nil {
			t.Fatal(err)
		}
		return result.ReleasedAt != 0 && !result.ReclaimPending
	})
	row, _ := adapterStartStatusRow(t, gwURL, admin, "browser:webbridge:work")
	if row["state"] != "tool_unavailable" || !strings.Contains(fmt.Sprint(row["reason"]), "extension is not connected") {
		t.Fatalf("resource after offline reclaim=%v", row)
	}
	if err := os.WriteFile(state, []byte("true"), 0o600); err != nil {
		t.Fatal(err)
	}
	waitWebBridgeResourceState(t, gwURL, admin, "mac1", "browser:webbridge:work", "")
	recovered := acquireSlotLease(t, gwURL, agent, "webbridge:work")
	if _, err := os.Stat(capture); !os.IsNotExist(err) {
		t.Fatalf("cleanup sent /command: %v", err)
	}
	runCLI(t, aruBin, "lease", "release", "--lease", recovered, "--gateway", gwURL, "--token", agent)

	t.Run("node restart loses proof", func(t *testing.T) {
		dir := t.TempDir()
		admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
		gwURL := startGatewayProc(t, dir)
		agent := mustAgentToken(t, gwURL, admin, "webbridge-restart", "mac1:browser:webbridge:work", "")
		device := mustDeviceToken(t, gwURL, admin, "mac1")
		fake := filepath.Join(t.TempDir(), "fake-webbridge")
		writeFakeWebBridge(t, fake)
		nodeDir, state, capture := t.TempDir(), filepath.Join(t.TempDir(), "extension"), filepath.Join(t.TempDir(), "commands.jsonl")
		if err := os.WriteFile(state, []byte("true"), 0o600); err != nil {
			t.Fatal(err)
		}
		config, err := json.Marshal(map[string]any{"profiles": []any{map[string]any{
			"name": "work", "command": fake, "args": []string{"--addr", "127.0.0.1:{port}", "--capture", capture, "--extension-state", state},
		}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(nodeDir, "webbridge.json"), config, 0o600); err != nil {
			t.Fatal(err)
		}
		newNode := func() *exec.Cmd {
			return exec.Command(aruBin, "node", "run", "--gateway", gwURL, "--token", device, "--device", "mac1", "--data-dir", nodeDir)
		}
		first := newNode()
		boot := startAndWait(t, first, "connected boot_id=")
		waitCLIStatus(t, gwURL, admin, "mac1", "online")
		waitWebBridgeResourceState(t, gwURL, admin, "mac1", "browser:webbridge:work", "")
		lease := acquireSlotLease(t, gwURL, agent, "webbridge:work")
		raw := runCLI(t, aruBin, "call", "--lease", lease, "--resource", "browser:webbridge:work", "--tool", "snapshot", "--params", `{}`, "--call-id", "c_before_restart", "--gateway", gwURL, "--token", agent)
		var call struct{ Status string }
		if err := json.Unmarshal(raw, &call); err != nil || call.Status != "SUCCEEDED" {
			t.Fatalf("before restart call=%s err=%v", raw, err)
		}
		if got := capturedSessions(t, capture, "snapshot"); len(got) != 1 || got[bareLeaseID(lease)+":work"] != 1 {
			t.Fatalf("actual snapshot requests=%v", got)
		}
		if err := os.WriteFile(state, []byte("false"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Kill(-first.Process.Pid, syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
		_, _ = first.Process.Wait()
		second := newNode()
		if next := startAndWait(t, second, "connected boot_id="); next == boot {
			t.Fatalf("node restart reused boot id %q", boot)
		}
		waitWebBridgeResourceState(t, gwURL, admin, "mac1", "browser:webbridge:work", "quarantined")
		if got := capturedSessions(t, capture, "close_session"); len(got) != 0 {
			t.Fatalf("offline restart sent close_session: %v", got)
		}
	})
}
