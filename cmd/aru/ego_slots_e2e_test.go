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

func startEgoSlotsNode(t *testing.T) (gwURL, admin, agent, spaces, stdinLog, appArgv, profileDir string) {
	t.Helper()
	dir := t.TempDir()
	admin = strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", dir)
	gwURL = "http://" + startAndWait(t, gw, "listening on ")
	device := mustDeviceToken(t, gwURL, admin, "mac1")
	agent = mustAgentToken(t, gwURL, admin, "u1", "mac1:browser:work,mac1:browser:work#1,mac1:browser:work#2", "exec")

	app, err := filepath.Abs("../../adapter/ego/testdata/fake_app.sh")
	if err != nil {
		t.Fatal(err)
	}
	cli, err := filepath.Abs("../../adapter/ego/testdata/fake_cli.sh")
	if err != nil {
		t.Fatal(err)
	}
	nodeDir := t.TempDir()
	profiles, err := json.Marshal([]map[string]any{{"name": "work", "app": app, "cli": cli, "slots": 2}})
	if err != nil {
		t.Fatal(err)
	}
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
	spaces = filepath.Join(nodeDir, "spaces")
	stdinLog = filepath.Join(nodeDir, "stdin.log")
	appArgv = filepath.Join(nodeDir, "app.argv")
	profileDir = filepath.Join(nodeDir, "ego", "profiles", "work")
	t.Setenv("EGO_APP_ARGV", appArgv)
	t.Setenv("EGO_CLI_ARGV", filepath.Join(nodeDir, "cli.argv"))
	t.Setenv("EGO_CLI_STDIN", filepath.Join(nodeDir, "cli.stdin"))
	t.Setenv("EGO_READY_MARKER", filepath.Join(nodeDir, "ready.marker"))
	t.Setenv("EGO_FAKE_PROFILE_DIR", profileDir)
	t.Setenv("EGO_FAKE_SPACES", spaces)
	t.Setenv("EGO_CLI_STDIN_LOG", stdinLog)
	t.Setenv("EGO_CLI_MODE", "")
	node := exec.Command(aruBin, "node", "run", "--gateway", gwURL, "--token", device, "--device", "mac1", "--data-dir", nodeDir, "--allow-exec")
	startAndWait(t, node, "connected boot_id=")
	waitCLIStatus(t, gwURL, admin, "mac1", "online")
	return gwURL, admin, agent, spaces, stdinLog, appArgv, profileDir
}

func TestE2EEgoSlotsTwoLeasesShareOneInstance(t *testing.T) {
	gwURL, _, agent, spaces, stdinLog, appArgv, profileDir := startEgoSlotsNode(t)
	for _, resource := range []string{"browser:work#1", "browser:work#2"} {
		tools := runCLI(t, aruBin, "device", "tools", "--device", "mac1", "--resource", resource, "--gateway", gwURL, "--token", agent)
		if !strings.Contains(string(tools), `"adapter":"ego"`) {
			t.Fatalf("tools %s=%s", resource, tools)
		}
	}
	missing := runExpectFail(t, aruBin, "device", "tools", "--device", "mac1", "--resource", "browser:work", "--gateway", gwURL, "--token", agent)
	if !strings.Contains(string(missing), "NOT_FOUND") {
		t.Fatalf("slots=2 tools browser:work=%s want NOT_FOUND", missing)
	}
	lease1 := acquireSlotLease(t, gwURL, agent, "work#1")
	lease2 := acquireSlotLease(t, gwURL, agent, "work#2")
	var wg sync.WaitGroup
	errs := make(chan string, 2)
	for _, item := range []struct{ id, lease, resource, script string }{
		{"c_slot1", lease1, "browser:work#1", "console.log('slot1')"},
		{"c_slot2", lease2, "browser:work#2", "console.log('slot2')"},
	} {
		wg.Add(1)
		go func(item struct{ id, lease, resource, script string }) {
			defer wg.Done()
			raw := runCLI(t, aruBin, "call", "--lease", item.lease, "--resource", item.resource,
				"--tool", "run_script", "--params", `{"script":"`+item.script+`"}`, "--call-id", item.id,
				"--gateway", gwURL, "--token", agent)
			if !strings.Contains(string(raw), `"status":"SUCCEEDED"`) {
				errs <- item.id + " " + string(raw)
			}
		}(item)
	}
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Fatal(msg)
	}
	// 跨发布边界：真实发给假 ego CLI 的脚本里，两个租约各自拿到 aru-<租约ID> 空间。
	body, err := os.ReadFile(stdinLog)
	if err != nil {
		t.Fatal(err)
	}
	for _, leaseID := range []string{lease1, lease2} {
		want := `"space":"aru-` + leaseID + `"`
		if !strings.Contains(string(body), want) {
			t.Fatalf("stdin log missing %s:\n%s", want, body)
		}
	}
	// 一个 profile 只起一个实例：fake_app.sh 覆盖写 argv，仍是一次启动的形状。
	argv, err := os.ReadFile(appArgv)
	if err != nil || string(argv) != "--ego-server-name=aru-work\n--user-data-dir="+profileDir+"\n" {
		t.Fatalf("app argv=%q err=%v", argv, err)
	}
	pid := readEgoInstancePID(t, filepath.Join(profileDir, "fake.pid"))

	runCLI(t, aruBin, "lease", "release", "--lease", lease1, "--gateway", gwURL, "--token", agent)
	waitSpacesWithout(t, spaces, "aru-"+lease1)
	if left, err := os.ReadFile(spaces); err != nil || !strings.Contains(string(left), "aru-"+lease2) {
		t.Fatalf("spaces after slot#1 release=%s err=%v", left, err)
	}
	if !processAliveEgo(pid) {
		t.Fatal("slot#1 release stopped the shared instance")
	}
	runCLI(t, aruBin, "lease", "release", "--lease", lease2, "--gateway", gwURL, "--token", agent)
	waitEgoGroupStopped(t, pid)
}

func TestE2EEgoSlotsTimeoutKeepsInstanceAndExitQuarantinesAll(t *testing.T) {
	gwURL, admin, agent, _, _, appArgv, profileDir := startEgoSlotsNode(t)
	lease1 := acquireSlotLease(t, gwURL, agent, "work#1")
	lease2 := acquireSlotLease(t, gwURL, agent, "work#2")
	timeoutRaw := runCLI(t, aruBin, "call", "--lease", lease1, "--resource", "browser:work#1",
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
	okRaw := runCLI(t, aruBin, "call", "--lease", lease2, "--resource", "browser:work#2",
		"--tool", "run_script", "--params", `{"script":"console.log('still-ok')"}`, "--call-id", "c_slot2_after_timeout",
		"--gateway", gwURL, "--token", agent)
	if !strings.Contains(string(okRaw), `"status":"SUCCEEDED"`) {
		t.Fatalf("other slot call after timeout=%s", okRaw)
	}
	pid := readEgoInstancePID(t, filepath.Join(profileDir, "fake.pid"))
	if !processAliveEgo(pid) {
		t.Fatal("timeout stopped the shared instance")
	}
	// 实例意外退出：两个租约都按各自槽资源收到丢失通知。
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitWebBridgeResourceState(t, gwURL, admin, "mac1", "browser:work#1", "quarantined")
	waitWebBridgeResourceState(t, gwURL, admin, "mac1", "browser:work#2", "quarantined")
	argv, err := os.ReadFile(appArgv)
	if err != nil || string(argv) != "--ego-server-name=aru-work\n--user-data-dir="+profileDir+"\n" {
		t.Fatalf("app argv=%q err=%v (unexpected instance restart)", argv, err)
	}
}

func readEgoInstancePID(t *testing.T, path string) int {
	t.Helper()
	pid, err := readEgoPID(path)
	if err != nil {
		t.Fatal(err)
	}
	return pid
}

func processAliveEgo(pid int) bool { return syscall.Kill(pid, 0) == nil }

func waitSpacesWithout(t *testing.T, path, prefix string) {
	t.Helper()
	deadline := time.NewTimer(15 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		if body, err := os.ReadFile(path); err == nil && !strings.Contains(string(body), prefix) {
			return
		}
		select {
		case <-tick.C:
		case <-deadline.C:
			body, _ := os.ReadFile(path)
			t.Fatalf("spaces still contains %s: %s", prefix, body)
		}
	}
}
