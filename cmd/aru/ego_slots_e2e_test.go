package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// must fails the test on a non-nil error.
func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func startEgoSlotsNode(t *testing.T) (gwURL, admin, agent, spaces, stdinLog, appArgv, profileDir string) {
	t.Helper()
	dir := t.TempDir()
	admin = strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", dir)
	gwURL = "http://" + startAndWait(t, gw, "listening on ")
	device := mustDeviceToken(t, gwURL, admin, "mac1")
	agent = mustAgentToken(t, gwURL, admin, "u1", "mac1:browser:ego:work,mac1:browser:ego:work#1,mac1:browser:ego:work#2", "exec")

	app, err := filepath.Abs("../../adapter/ego/testdata/fake_app.sh")
	must(t, err)
	cli, err := filepath.Abs("../../adapter/ego/testdata/fake_cli.sh")
	must(t, err)
	nodeDir := t.TempDir()
	profiles, err := json.Marshal([]map[string]any{{"name": "work", "app": app, "cli": cli, "slots": 2}})
	must(t, err)
	mustWriteFile := func(path, data string) {
		t.Helper()
		must(t, os.MkdirAll(filepath.Dir(path), 0o700))
		must(t, os.WriteFile(path, []byte(data), 0o600))
	}
	mustWriteFile(filepath.Join(nodeDir, "ego-profiles.json"), string(profiles))
	mustWriteFile(filepath.Join(nodeDir, "ego", "template", "Default", "Preferences"), "template")
	mustWriteFile(filepath.Join(nodeDir, "ego", "template", "SingletonLock"), "exclude")
	spaces = filepath.Join(nodeDir, "spaces")
	stdinLog = filepath.Join(nodeDir, "stdin.log")
	appArgv = filepath.Join(nodeDir, "app.argv")
	profileDir = filepath.Join(nodeDir, "ego", "profiles", "work")
	spaceEnv := map[string]string{
		"EGO_APP_ARGV": appArgv, "EGO_CLI_ARGV": filepath.Join(nodeDir, "cli.argv"),
		"EGO_CLI_STDIN": filepath.Join(nodeDir, "cli.stdin"), "EGO_READY_MARKER": filepath.Join(nodeDir, "ready.marker"),
		"EGO_FAKE_PROFILE_DIR": profileDir, "EGO_FAKE_SPACES": spaces,
		"EGO_CLI_STDIN_LOG": stdinLog, "EGO_CLI_MODE": "",
	}
	for k, v := range spaceEnv {
		t.Setenv(k, v)
	}
	node := exec.Command(aruBin, "node", "run", "--gateway", gwURL, "--token", device, "--device", "mac1", "--data-dir", nodeDir, "--allow-exec")
	startAndWait(t, node, "connected boot_id=")
	waitCLIStatus(t, gwURL, admin, "mac1", "online")
	return gwURL, admin, agent, spaces, stdinLog, appArgv, profileDir
}

func TestE2EEgoSlotsTwoLeasesShareOneInstance(t *testing.T) {
	gwURL, _, agent, spaces, stdinLog, appArgv, profileDir := startEgoSlotsNode(t)
	for _, resource := range []string{"browser:ego:work#1", "browser:ego:work#2"} {
		tools := runCLI(t, aruBin, "device", "tools", "--device", "mac1", "--resource", resource, "--gateway", gwURL, "--token", agent)
		if !strings.Contains(string(tools), `"adapter":"ego"`) {
			t.Fatalf("tools %s=%s", resource, tools)
		}
	}
	missing := runExpectFail(t, aruBin, "device", "tools", "--device", "mac1", "--resource", "browser:ego:work", "--gateway", gwURL, "--token", agent)
	if !strings.Contains(string(missing), "NOT_FOUND") {
		t.Fatalf("slots=2 tools browser:ego:work=%s want NOT_FOUND", missing)
	}
	lease1 := acquireSlotLease(t, gwURL, agent, "ego:work#1")
	lease2 := acquireSlotLease(t, gwURL, agent, "ego:work#2")
	var wg sync.WaitGroup
	errs := make(chan string, 2)
	call := func(id, lease, resource, script string) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			raw := runCLI(t, aruBin, "call", "--lease", lease, "--resource", resource,
				"--tool", "run_script", "--params", `{"script":"`+script+`"}`, "--call-id", id,
				"--gateway", gwURL, "--token", agent)
			if !strings.Contains(string(raw), `"status":"SUCCEEDED"`) {
				errs <- id + " " + string(raw)
			}
		}()
	}
	call("c_slot1", lease1, "browser:ego:work#1", "console.log('slot1')")
	call("c_slot2", lease2, "browser:ego:work#2", "console.log('slot2')")
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Fatal(msg)
	}
	// 跨发布边界：真实发给假 ego CLI 的脚本里，两个租约各自拿到 aru-<租约ID> 空间。
	body, err := os.ReadFile(stdinLog)
	must(t, err)
	for _, leaseID := range []string{lease1, lease2} {
		if want := `"space":"aru-` + strings.SplitN(leaseID, ".", 2)[0] + `"`; !strings.Contains(string(body), want) {
			t.Fatalf("stdin log missing %s:\n%s", want, body)
		}
	}
	assertSingleInstanceArgv(t, appArgv, profileDir)
	pid, err := readEgoPID(filepath.Join(profileDir, "fake.pid"))
	must(t, err)

	runCLI(t, aruBin, "lease", "release", "--lease", lease1, "--gateway", gwURL, "--token", agent)
	waitSpacesReady(t, spaces, func(got []map[string]any) bool {
		return !spaceNamed(got, "aru-"+strings.SplitN(lease1, ".", 2)[0]) && spaceNamed(got, "aru-"+strings.SplitN(lease2, ".", 2)[0])
	})
	if !processAliveEgo(pid) {
		t.Fatal("slot#1 release stopped the shared instance")
	}
	runCLI(t, aruBin, "lease", "release", "--lease", lease2, "--gateway", gwURL, "--token", agent)
	waitEgoGroupStopped(t, pid)
}

func TestE2EEgoSlotsTimeoutKeepsInstanceAndExitQuarantinesAll(t *testing.T) {
	gwURL, admin, agent, _, _, appArgv, profileDir := startEgoSlotsNode(t)
	lease1 := acquireSlotLease(t, gwURL, agent, "ego:work#1")
	lease2 := acquireSlotLease(t, gwURL, agent, "ego:work#2")
	timeoutRaw := runCLI(t, aruBin, "call", "--lease", lease1, "--resource", "browser:ego:work#1",
		"--tool", "run_script", "--params", `{"script":"RUN_HANG","timeout_seconds":1}`, "--call-id", "c_slot1_timeout",
		"--gateway", gwURL, "--token", agent)
	var timed struct {
		Result struct {
			Timeout bool `json:"timeout"`
		} `json:"result"`
	}
	if err := json.Unmarshal(timeoutRaw, &timed); err != nil || !timed.Result.Timeout {
		t.Fatalf("timeout call=%s err=%v", timeoutRaw, err)
	}
	// 超时只终止本次客户端：实例仍在，另一槽照常成功。
	okRaw := runCLI(t, aruBin, "call", "--lease", lease2, "--resource", "browser:ego:work#2",
		"--tool", "run_script", "--params", `{"script":"console.log('still-ok')"}`, "--call-id", "c_slot2_after_timeout",
		"--gateway", gwURL, "--token", agent)
	if !strings.Contains(string(okRaw), `"status":"SUCCEEDED"`) {
		t.Fatalf("other slot call after timeout=%s", okRaw)
	}
	pid, err := readEgoPID(filepath.Join(profileDir, "fake.pid"))
	must(t, err)
	if !processAliveEgo(pid) {
		t.Fatal("timeout stopped the shared instance")
	}
	// 实例意外退出：两个租约都按各自槽资源收到丢失通知。
	must(t, syscall.Kill(pid, syscall.SIGKILL))
	waitWebBridgeResourceState(t, gwURL, admin, "mac1", "browser:ego:work#1", "quarantined")
	waitWebBridgeResourceState(t, gwURL, admin, "mac1", "browser:ego:work#2", "quarantined")
	assertSingleInstanceArgv(t, appArgv, profileDir)
}

func assertSingleInstanceArgv(t *testing.T, appArgv, profileDir string) {
	t.Helper()
	// fake_app.sh 每次启动覆盖写 argv；形状不变说明实例从未重启（共享单实例）。
	argv, err := os.ReadFile(appArgv)
	if err != nil || string(argv) != "--ego-server-name=aru-work\n--user-data-dir="+profileDir+"\n" {
		t.Fatalf("app argv=%q err=%v (unexpected instance restart)", argv, err)
	}
}
func processAliveEgo(pid int) bool { return syscall.Kill(pid, 0) == nil }

func waitSpacesReady(t *testing.T, path string, ready func([]map[string]any) bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	var lastBody []byte
	var lastErr error
	for {
		body, err := os.ReadFile(path)
		lastBody, lastErr = body, err
		if spacesJSONReady(body, err, ready) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("spaces not ready: body=%s err=%v", lastBody, lastErr)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func spacesJSONReady(body []byte, err error, ready func([]map[string]any) bool) bool {
	if err != nil {
		return false
	}
	var spaces []map[string]any
	if json.Unmarshal(body, &spaces) != nil {
		return false
	}
	return ready(spaces)
}

func spaceNamed(spaces []map[string]any, name string) bool {
	for _, s := range spaces {
		n, _ := s["name"].(string)
		if n == name {
			return true
		}
	}
	return false
}

func spacesLacksPrefix(body []byte, prefix string) bool {
	return !strings.Contains(string(body), prefix)
}

func TestSpacesReadyRejectsEmptyIntermediate(t *testing.T) {
	gone, stay := "aru-lease1", "aru-lease2"
	ready := func(got []map[string]any) bool {
		return !spaceNamed(got, gone) && spaceNamed(got, stay)
	}
	empty := []byte("")
	if !spacesLacksPrefix(empty, gone) {
		t.Fatal("old prefix check should treat empty file as lease1 gone")
	}
	if spacesJSONReady(empty, nil, ready) {
		t.Fatal("new ready check accepted empty file")
	}
	torn := []byte("[")
	if !spacesLacksPrefix(torn, gone) {
		t.Fatal("old prefix check should treat truncated JSON as lease1 gone")
	}
	if spacesJSONReady(torn, nil, ready) {
		t.Fatal("new ready check accepted truncated JSON")
	}
	target := []byte(`[{"name":"aru-lease2"}]`)
	if !spacesJSONReady(target, nil, ready) {
		t.Fatal("new ready check rejected complete target state")
	}
	both := []byte(`[{"name":"aru-lease1"},{"name":"aru-lease2"}]`)
	if spacesJSONReady(both, nil, ready) {
		t.Fatal("new ready check accepted pre-release state")
	}
}
