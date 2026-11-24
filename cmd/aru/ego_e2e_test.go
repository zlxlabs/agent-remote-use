//go:build !windows

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestE2EEgoRunScriptFilesTimeoutAndRelease(t *testing.T) {
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", dir)
	gwURL := "http://" + startAndWait(t, gw, "listening on ")
	device := mustDeviceToken(t, gwURL, admin, "mac1")
	agent := mustAgentToken(t, gwURL, admin, "u1", "mac1:browser:ego:work", "exec")
	noExec := mustAgentToken(t, gwURL, admin, "u2", "mac1:browser:ego:work", "")

	app, err := filepath.Abs("../../adapter/ego/testdata/fake_app.sh")
	if err != nil {
		t.Fatal(err)
	}
	cli, err := filepath.Abs("../../adapter/ego/testdata/fake_cli.sh")
	if err != nil {
		t.Fatal(err)
	}
	nodeDir := t.TempDir()
	profiles, _ := json.Marshal([]map[string]string{{"name": "work", "app": app, "cli": cli}})
	if err := os.WriteFile(filepath.Join(nodeDir, "ego-profiles.json"), profiles, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(nodeDir, "ego", "template", "Default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nodeDir, "ego", "template", "Default", "Preferences"), []byte("template"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nodeDir, "ego", "template", "SingletonLock"), []byte("exclude"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("0.6.2.9:1", filepath.Join(nodeDir, "ego", "template", "RunningChromeVersion")); err != nil {
		t.Fatal(err)
	}
	externalTemplateFile := filepath.Join(nodeDir, "outside-template")
	if err := os.WriteFile(externalTemplateFile, []byte("must not be copied"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(externalTemplateFile, filepath.Join(nodeDir, "ego", "template", "ExternalLink")); err != nil {
		t.Fatal(err)
	}
	appArgv := filepath.Join(nodeDir, "app.argv")
	cliArgv := filepath.Join(nodeDir, "cli.argv")
	cliStdin := filepath.Join(nodeDir, "cli.stdin")
	readyMarker := filepath.Join(nodeDir, "ready.marker")
	outputPathFile := filepath.Join(nodeDir, "output-path")
	t.Setenv("EGO_APP_ARGV", appArgv)
	t.Setenv("EGO_CLI_ARGV", cliArgv)
	t.Setenv("EGO_CLI_STDIN", cliStdin)
	t.Setenv("EGO_READY_MARKER", readyMarker)
	t.Setenv("EGO_FAKE_PROFILE_DIR", filepath.Join(nodeDir, "ego", "profiles", "work"))
	t.Setenv("EGO_FAKE_OUTPUT_PATH_FILE", outputPathFile)
	t.Setenv("EGO_CLI_MODE", "")

	node := exec.Command(aruBin, "node", "run", "--gateway", gwURL, "--token", device, "--device", "mac1", "--data-dir", nodeDir, "--allow-exec")
	startAndWait(t, node, "connected boot_id=")
	waitCLIStatus(t, gwURL, admin, "mac1", "online")

	toolsRaw := runCLI(t, aruBin, "device", "tools", "--device", "mac1", "--resource", "browser:ego:work", "--gateway", gwURL, "--token", agent)
	var tools struct {
		Adapter string `json:"adapter"`
		Tools   []struct {
			Name        string         `json:"name"`
			InputSchema map[string]any `json:"input_schema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(toolsRaw, &tools); err != nil {
		t.Fatal(err, string(toolsRaw))
	}
	if tools.Adapter != "ego" || len(tools.Tools) != 1 || tools.Tools[0].Name != "run_script" {
		t.Fatalf("device tools=%s", toolsRaw)
	}
	properties, _ := tools.Tools[0].InputSchema["properties"].(map[string]any)
	outputSchema, _ := properties["output"].(map[string]any)
	if outputSchema["type"] != "null" || outputSchema["description"] != "传 null 时节点分配输出路径，脚本写到 aru.output" {
		t.Fatalf("device_tools output schema=%v", outputSchema)
	}

	noCapLease := acquireEgoLease(t, gwURL, noExec)
	denied := runExpectFail(t, aruBin, "call", "--lease", noCapLease, "--resource", "browser:ego:work", "--tool", "run_script",
		"--params", `{"script":"must not run"}`, "--call-id", "ego-denied", "--gateway", gwURL, "--token", noExec)
	if !bytes.Contains(denied, []byte("CAPABILITY_DENIED")) {
		t.Fatalf("missing exec capability was not denied: %s", denied)
	}
	runCLI(t, aruBin, "lease", "release", "--lease", noCapLease, "--gateway", gwURL, "--token", noExec)
	waitStatusResources(t, gwURL, admin, "mac1")

	leaseID := acquireEgoLease(t, gwURL, agent)
	leaseReleased := false
	t.Cleanup(func() {
		if !leaseReleased {
			_, _ = exec.Command(aruBin, "lease", "release", "--lease", leaseID, "--gateway", gwURL, "--token", agent).CombinedOutput()
		}
	})
	input := filepath.Join(t.TempDir(), "input.txt")
	if err := os.WriteFile(input, []byte("input bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	var uploaded struct {
		FileID string `json:"file_id"`
	}
	if err := json.Unmarshal(runCLI(t, aruBin, "file", "put", input, "--resource", "browser:ego:work", "--lease", leaseID, "--gateway", gwURL, "--token", agent), &uploaded); err != nil || uploaded.FileID == "" {
		t.Fatalf("file put=%s err=%v", uploaded.FileID, err)
	}
	leaseShort := strings.SplitN(leaseID, ".", 2)[0]
	params := `{"script":"console.log('ego e2e')","files":["aru-file:` + uploaded.FileID + `"],"output":null}`
	callRaw := runCLI(t, aruBin, "call", "--lease", leaseID, "--resource", "browser:ego:work", "--tool", "run_script",
		"--params", params, "--call-id", "ego-run-script", "--gateway", gwURL, "--token", agent)
	var call struct {
		Status string          `json:"status"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(callRaw, &call); err != nil || call.Status != "SUCCEEDED" {
		t.Fatalf("run_script status=%s err=%v body=%s", call.Status, err, callRaw)
	}
	var result struct {
		Stdout   string `json:"stdout"`
		Stderr   string `json:"stderr"`
		ExitCode int    `json:"exit_code"`
		Output   string `json:"output"`
	}
	if err := json.Unmarshal(call.Result, &result); err != nil {
		t.Fatal(err, string(call.Result))
	}
	if result.ExitCode != 0 || result.Stdout != "fake stdout\n" || !strings.Contains(result.Stderr, "ego e2e") || result.Output == "" {
		t.Fatalf("run_script result=%+v", result)
	}
	profileDir := filepath.Join(nodeDir, "ego", "profiles", "work")
	for _, skipped := range []string{"RunningChromeVersion", "ExternalLink"} {
		if _, err := os.Lstat(filepath.Join(profileDir, skipped)); !os.IsNotExist(err) {
			t.Fatalf("template symlink %q was copied or followed: err=%v", skipped, err)
		}
	}
	wantAppArgv := "--ego-server-name=aru-work\n--user-data-dir=" + filepath.Join(nodeDir, "ego", "profiles", "work") + "\n"
	if got, err := os.ReadFile(appArgv); err != nil || string(got) != wantAppArgv {
		t.Fatalf("actual app argv=%q err=%v want=%q", got, err, wantAppArgv)
	}
	if got, err := os.ReadFile(cliArgv); err != nil || string(got) != "--ego-server-name=aru-work\nnodejs\n" {
		t.Fatalf("actual CLI argv=%q err=%v", got, err)
	}
	stdin, err := os.ReadFile(cliStdin)
	if err != nil {
		t.Fatal(err)
	}
	inputPath := filepath.Join(nodeDir, "leases", leaseShort, "files", uploaded.FileID, "input.txt")
	stdinStr := string(stdin)
	if !strings.Contains(stdinStr, inputPath) || strings.Contains(stdinStr, `"session"`) || strings.Contains(stdinStr, "--") {
		t.Fatalf("actual CLI stdin=%q", stdin)
	}
	const outputKey = `"output":"`
	i := strings.Index(stdinStr, outputKey)
	if i < 0 {
		t.Fatalf("stdin missing output field: %q", stdin)
	}
	rest := stdinStr[i+len(outputKey):]
	j := strings.Index(rest, `"`)
	if j < 0 {
		t.Fatalf("stdin output field unterminated: %q", stdin)
	}
	gotOutput := rest[:j]
	wantPrefix := filepath.Join(nodeDir, "leases", leaseShort, "out") + string(filepath.Separator)
	if !strings.HasPrefix(gotOutput, wantPrefix) {
		t.Fatalf("output path=%q want under %s", gotOutput, wantPrefix)
	}
	parts := strings.Split(strings.TrimPrefix(gotOutput, wantPrefix), string(filepath.Separator))
	if len(parts) != 2 || parts[0] == "" || parts[1] != "output" || strings.ContainsAny(parts[0], `/\\`) {
		t.Fatalf("output path=%q want .../out/<non-empty dispatch_id>/output", gotOutput)
	}
	download := filepath.Join(t.TempDir(), "output.bin")
	runCLI(t, aruBin, "file", "get", result.Output, "--out", download, "--lease", leaseID, "--gateway", gwURL, "--token", agent)
	if got, err := os.ReadFile(download); err != nil || string(got) != "ego-output-bytes" {
		t.Fatalf("downloaded output=%q err=%v", got, err)
	}

	firstPID, err := readEgoPID(filepath.Join(profileDir, "fake.pid"))
	if err != nil {
		t.Fatal(err)
	}
	timeoutRaw := runCLI(t, aruBin, "call", "--lease", leaseID, "--resource", "browser:ego:work", "--tool", "run_script",
		"--params", `{"script":"RUN_HANG","timeout_seconds":1}`, "--call-id", "ego-timeout", "--gateway", gwURL, "--token", agent)
	var timed struct {
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(timeoutRaw, &timed); err != nil {
		t.Fatal(err, string(timeoutRaw))
	}
	var timeoutResult struct {
		Timeout bool `json:"timeout"`
	}
	if err := json.Unmarshal(timed.Result, &timeoutResult); err != nil || !timeoutResult.Timeout {
		t.Fatalf("timeout result=%s err=%v", timed.Result, err)
	}
	waitEgoGroupStopped(t, firstPID)

	// A following call gets a newly launched instance after timeout termination.
	restartRaw := runCLI(t, aruBin, "call", "--lease", leaseID, "--resource", "browser:ego:work", "--tool", "run_script",
		"--params", `{"script":"console.log('restarted')"}`, "--call-id", "ego-after-timeout", "--gateway", gwURL, "--token", agent)
	var restarted struct {
		Status string          `json:"status"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(restartRaw, &restarted); err != nil || restarted.Status != "SUCCEEDED" {
		t.Fatalf("post-timeout call=%s err=%v", restartRaw, err)
	}
	var omittedOutput map[string]any
	if err := json.Unmarshal(restarted.Result, &omittedOutput); err != nil {
		t.Fatal(err, string(restarted.Result))
	}
	if _, exists := omittedOutput["output"]; exists {
		t.Fatalf("omitting output unexpectedly allocated one: result=%s", restarted.Result)
	}
	secondPID, err := readEgoPID(filepath.Join(profileDir, "fake.pid"))
	if err != nil || secondPID == firstPID {
		t.Fatalf("instance was not restarted: first=%d second=%d err=%v", firstPID, secondPID, err)
	}
	runCLI(t, aruBin, "lease", "release", "--lease", leaseID, "--gateway", gwURL, "--token", agent)
	leaseReleased = true
	waitEgoGroupStopped(t, secondPID)
}

func acquireEgoLease(t *testing.T, gw, token string) string {
	t.Helper()
	var out struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(runCLI(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--browser", "ego:work", "--gateway", gw, "--token", token), &out); err != nil || out.LeaseID == "" {
		t.Fatalf("ego lease=%q err=%v", out.LeaseID, err)
	}
	return out.LeaseID
}

func readEgoPID(path string) (int, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(string(b))
}

func waitEgoGroupStopped(t *testing.T, pgid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		out, err := exec.Command("ps", "-axo", "pgid=,stat=").Output()
		if err != nil {
			t.Fatal(err)
		}
		live := false
		for _, line := range strings.Split(string(out), "\n") {
			fields := strings.Fields(line)
			if len(fields) >= 2 && fields[0] == strconv.Itoa(pgid) && !strings.HasPrefix(fields[1], "Z") {
				live = true
				break
			}
		}
		if !live {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("ego process group %d still has a live process", pgid)
}
