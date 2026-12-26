package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestWebBridgeSlotsTwoLeasesShareOneDaemon(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gwURL := startGatewayProc(t, dir)
	agent := mustAgentToken(t, gwURL, admin, "webbridge-slots", "mac1:browser:webbridge:work,mac1:browser:webbridge:work#1,mac1:browser:webbridge:work#2", "")
	device := mustDeviceToken(t, gwURL, admin, "mac1")

	fake := filepath.Join(t.TempDir(), "fake-webbridge")
	writeFakeWebBridge(t, fake)
	nodeDir := t.TempDir()
	capture := filepath.Join(t.TempDir(), "commands.jsonl")
	config, err := json.Marshal(map[string]any{"profiles": []any{map[string]any{
		"name": "work", "command": fake, "slots": 2, "args": []string{"--addr", "127.0.0.1:{port}", "--capture", capture},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nodeDir, "webbridge.json"), config, 0o600); err != nil {
		t.Fatal(err)
	}
	node := exec.Command(aruBin, "node", "run", "--gateway", gwURL, "--token", device, "--device", "mac1", "--data-dir", nodeDir)
	node.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	startAndWait(t, node, "connected boot_id=")
	waitCLIStatus(t, gwURL, admin, "mac1", "online")
	for _, resource := range []string{"browser:webbridge:work#1", "browser:webbridge:work#2"} {
		waitWebBridgeResourceState(t, gwURL, admin, "mac1", resource, "")
		tools := runCLI(t, aruBin, "device", "tools", "--device", "mac1", "--resource", resource, "--gateway", gwURL, "--token", agent)
		if !strings.Contains(string(tools), `"adapter":"webbridge"`) {
			t.Fatalf("tools %s=%s", resource, tools)
		}
	}
	missing := runExpectFail(t, aruBin, "device", "tools", "--device", "mac1", "--resource", "browser:webbridge:work", "--gateway", gwURL, "--token", agent)
	if !strings.Contains(string(missing), "NOT_FOUND") {
		t.Fatalf("slots=2 tools browser:webbridge:work=%s want NOT_FOUND", missing)
	}

	lease1 := acquireSlotLease(t, gwURL, agent, "webbridge:work#1")
	lease2 := acquireSlotLease(t, gwURL, agent, "webbridge:work#2")
	var wg sync.WaitGroup
	errs := make(chan string, 2)
	for _, item := range []struct{ id, lease, resource string }{
		{"c_slot1", lease1, "browser:webbridge:work#1"},
		{"c_slot2", lease2, "browser:webbridge:work#2"},
	} {
		wg.Add(1)
		go func(item struct{ id, lease, resource string }) {
			defer wg.Done()
			raw := runCLI(t, aruBin, "call", "--lease", item.lease, "--resource", item.resource,
				"--tool", "screenshot", "--params", `{}`, "--call-id", item.id,
				"--gateway", gwURL, "--token", agent)
			var call struct{ Status, Error string }
			if err := json.Unmarshal(raw, &call); err != nil || call.Status != "SUCCEEDED" {
				errs <- item.id + " " + string(raw)
			}
		}(item)
	}
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Fatal(msg)
	}

	sessions := capturedSessions(t, capture, "screenshot")
	if sessions[bareLeaseID(lease1)+":work#1"] != 1 || sessions[bareLeaseID(lease2)+":work#2"] != 1 || len(sessions) != 2 {
		t.Fatalf("concurrent screenshot sessions=%v want %s:work#1 and %s:work#2", sessions, lease1, lease2)
	}

	meta, err := os.ReadFile(capture + ".env")
	if err != nil {
		t.Fatal(err)
	}
	var daemon struct {
		Profile, PID string
	}
	if err := json.Unmarshal(meta, &daemon); err != nil || daemon.Profile != "work" {
		t.Fatalf("shared daemon metadata=%s err=%v", meta, err)
	}

	released := lease1
	runCLI(t, aruBin, "lease", "release", "--lease", released, "--gateway", gwURL, "--token", agent)
	waitWebBridgeResourceState(t, gwURL, admin, "mac1", "browser:webbridge:work#1", "")
	closes := capturedSessions(t, capture, "close_session")
	if closes[bareLeaseID(released)+":work#1"] != 1 || closes[bareLeaseID(lease2)+":work#2"] != 0 {
		t.Fatalf("release close_session=%v want only %s:work#1", closes, released)
	}
	lease1 = acquireSlotLease(t, gwURL, agent, "webbridge:work#1")
	reheld := runCLI(t, aruBin, "call", "--lease", lease1, "--resource", "browser:webbridge:work#1",
		"--tool", "screenshot", "--params", `{}`, "--call-id", "c_slot1_rehold",
		"--gateway", gwURL, "--token", agent)
	if !strings.Contains(string(reheld), `"status":"SUCCEEDED"`) {
		t.Fatalf("re-acquired slot#1 call=%s", reheld)
	}

	oldPID := readFakeDaemonPID(t, capture+".env")
	process, err := os.FindProcess(oldPID)
	if err != nil {
		t.Fatal(err)
	}
	if err := process.Kill(); err != nil {
		t.Fatal(err)
	}
	waitWebBridgeResourceState(t, gwURL, admin, "mac1", "browser:webbridge:work#1", "quarantined")
	waitWebBridgeResourceState(t, gwURL, admin, "mac1", "browser:webbridge:work#2", "quarantined")
	lost := runExpectFail(t, aruBin, "call", "--lease", lease2, "--resource", "browser:webbridge:work#2",
		"--tool", "screenshot", "--params", `{}`, "--call-id", "c_slot2_lost",
		"--gateway", gwURL, "--token", agent)
	if !strings.Contains(string(lost), "LEASE_EXPIRED") {
		t.Fatalf("lost slot#2 call=%s", lost)
	}
	waitWebBridgeReady(t, capture+".env", oldPID)
	clearRaw := runCLI(t, aruBin, "admin", "device", "clear", "--name", "mac1", "--gateway", gwURL, "--token", admin)
	if !strings.Contains(string(clearRaw), "browser:webbridge:work#1") || !strings.Contains(string(clearRaw), "browser:webbridge:work#2") {
		t.Fatalf("admin clear=%s", clearRaw)
	}
	waitWebBridgeResourceState(t, gwURL, admin, "mac1", "browser:webbridge:work#1", "")
	waitWebBridgeResourceState(t, gwURL, admin, "mac1", "browser:webbridge:work#2", "")
	again1 := waitAvailableAgain(t, gwURL, agent, "mac1", "browser:webbridge:work#1")
	again2 := waitAvailableAgain(t, gwURL, agent, "mac1", "browser:webbridge:work#2")
	runCLI(t, aruBin, "lease", "release", "--lease", again1, "--gateway", gwURL, "--token", agent)
	runCLI(t, aruBin, "lease", "release", "--lease", again2, "--gateway", gwURL, "--token", agent)
}

func TestWebBridgeFourSlotsRecoverFromColdStart(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, beforeReady string }{
		{"slow", `while [ ! -f "$2" ]; do sleep 0.1; done`},
		{"early_exit", `[ -f "$2" ] || exit 23`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
			gwURL := startGatewayProc(t, dir)
			device := mustDeviceToken(t, gwURL, admin, "mac1")
			nodeDir := t.TempDir()
			fake, gate, attempts := filepath.Join(nodeDir, "fake"), filepath.Join(nodeDir, "gate"), filepath.Join(nodeDir, "attempts")
			writeFakeWebBridge(t, fake)
			capture := filepath.Join(nodeDir, "work.jsonl")
			script := `printf '%s\n' "$$" >> "$1"; ` + tc.beforeReady + `; shift 2; exec "$@"`
			b, err := json.Marshal(map[string]any{"profiles": []any{
				map[string]any{"name": "work", "slots": 4, "command": "sh", "args": []string{"-c", script, "daemon", attempts, gate, fake, "--addr", "127.0.0.1:{port}", "--capture", capture}},
				map[string]any{"name": "sibling", "command": fake, "args": []string{"--addr", "127.0.0.1:{port}", "--capture", filepath.Join(nodeDir, "sibling.jsonl")}},
			}})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(nodeDir, "webbridge.json"), b, 0o600); err != nil {
				t.Fatal(err)
			}
			n := exec.Command(aruBin, "node", "run", "--gateway", gwURL, "--token", device, "--device", "mac1", "--data-dir", nodeDir)
			boot := startAndWait(t, n, "connected boot_id=")
			waitForCondition(t, "first WebBridge attempt", func() bool {
				body, err := os.ReadFile(attempts)
				return err == nil && len(strings.Fields(string(body))) > 0
			})
			waitWebBridgeResourceState(t, gwURL, admin, "mac1", "browser:webbridge:sibling", "")
			readStates := func(wantReady bool) bool {
				out := runCLI(t, aruBin, "status", "--gateway", gwURL, "--token", admin)
				if !statusResourceAvailable(out, "mac1", "browser:webbridge:sibling") {
					t.Fatal("sibling unavailable while the cold profile was recovering")
				}
				for i := 1; i <= 4; i++ {
					resource := fmt.Sprintf("browser:webbridge:work#%d", i)
					if wantReady {
						if !statusResourceAvailable(out, "mac1", resource) {
							return false
						}
					} else if state, ok := statusResourceState(out, "mac1", resource); !ok || state != "tool_unavailable" {
						t.Fatalf("cold slot %s state=%q present=%t", resource, state, ok)
					}
				}
				return true
			}
			readStates(false)
			if tc.name == "slow" {
				for end := time.Now().Add(5250 * time.Millisecond); time.Now().Before(end); {
					time.Sleep(250 * time.Millisecond)
					readStates(false)
				}
			}
			if err := os.WriteFile(gate, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(25 * time.Second)
			for !readStates(true) {
				if time.Now().After(deadline) {
					t.Fatal("four slots did not become available without admin clear")
				}
				time.Sleep(100 * time.Millisecond)
			}
			body, err := os.ReadFile(attempts)
			if err != nil {
				t.Fatal(err)
			}
			pids := strings.Fields(string(body))
			if tc.name == "slow" && len(pids) != 1 || tc.name == "early_exit" && len(pids) < 2 {
				t.Fatalf("unexpected WebBridge launch history: %v", pids)
			}
			if got := fmt.Sprint(readFakeDaemonPID(t, capture+".env")); got != pids[len(pids)-1] {
				t.Fatalf("available WebBridge PID=%s, launches=%v", got, pids)
			}
			sibling, observedBoot := adapterStartStatusRow(t, gwURL, admin, "browser:webbridge:sibling")
			if observedBoot != boot || sibling["state"] != "available" {
				t.Fatalf("sibling state=%v boot=%q, want available on original boot=%q", sibling["state"], observedBoot, boot)
			}
		})
	}
}

func acquireSlotLease(t *testing.T, gwURL, token, browser string) string {
	t.Helper()
	raw := runCLI(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--browser", browser, "--gateway", gwURL, "--token", token)
	var lease struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(raw, &lease); err != nil || lease.LeaseID == "" {
		t.Fatal(err, string(raw))
	}
	return lease.LeaseID
}

func capturedSessions(t *testing.T, path, action string) map[string]int {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]int{}
	for _, line := range strings.Split(strings.TrimSpace(string(body)), "\n") {
		var req struct {
			Action, Session string
		}
		if json.Unmarshal([]byte(line), &req) != nil || req.Action != action {
			continue
		}
		out[req.Session]++
	}
	return out
}

// TestWebBridgeExtensionReloadQuarantinesOnRelease（#481）：扩展静默重载
// （chrome.storage.session 被清空）后租约内归还，节点不得静默报干净——
// workId 中途变化必须使资源落入 quarantined 而非 available，原持有者无法
// 自解，管理员 admin device clear 解除后可重新申请并调用成功；
// tab_lifecycle 能力下节点实际发往守护进程的 close_session 请求体必须带
// args.mode="explicit"。旧实现只看外层 ok:true 会放回 available，改坏证明
// 即红。
func TestWebBridgeExtensionReloadQuarantinesOnRelease(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gwURL := startGatewayProc(t, dir)
	agent := mustAgentToken(t, gwURL, admin, "webbridge-reload", "mac1:browser:webbridge:work", "")
	device := mustDeviceToken(t, gwURL, admin, "mac1")

	fake := filepath.Join(t.TempDir(), "fake-webbridge")
	writeFakeWebBridge(t, fake)
	nodeDir := t.TempDir()
	capture := filepath.Join(t.TempDir(), "commands.jsonl")
	reload := filepath.Join(t.TempDir(), "extension-reload.txt")
	config, err := json.Marshal(map[string]any{"profiles": []any{map[string]any{
		"name": "work", "command": fake, "args": []string{
			"--addr", "127.0.0.1:{port}", "--capture", capture,
			"--tab-lifecycle", "--extension-reload", reload,
		},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nodeDir, "webbridge.json"), config, 0o600); err != nil {
		t.Fatal(err)
	}
	node := exec.Command(aruBin, "node", "run", "--gateway", gwURL, "--token", device, "--device", "mac1", "--data-dir", nodeDir)
	node.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	startAndWait(t, node, "connected boot_id=")
	waitCLIStatus(t, gwURL, admin, "mac1", "online")

	waitWebBridgeResourceState(t, gwURL, admin, "mac1", "browser:webbridge:work", "")
	lease := acquireSlotLease(t, gwURL, agent, "webbridge:work")
	navigated := runCLI(t, aruBin, "call", "--lease", lease, "--resource", "browser:webbridge:work",
		"--tool", "navigate", "--params", `{"url":"https://203.0.113.8/"}`, "--call-id", "c_reload_nav",
		"--gateway", gwURL, "--token", agent)
	if !strings.Contains(string(navigated), `"status":"SUCCEEDED"`) {
		t.Fatalf("navigate call=%s", navigated)
	}
	// 模拟扩展重载：清空扩展侧 session 记忆，下一次业务调用拿到新 workId
	// （适配器标 workIdChanged）。
	if err := os.WriteFile(reload, []byte("reload-1"), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshotted := runCLI(t, aruBin, "call", "--lease", lease, "--resource", "browser:webbridge:work",
		"--tool", "snapshot", "--params", `{}`, "--call-id", "c_reload_snap",
		"--gateway", gwURL, "--token", agent)
	if !strings.Contains(string(snapshotted), `"status":"SUCCEEDED"`) {
		t.Fatalf("snapshot after reload call=%s", snapshotted)
	}

	runCLI(t, aruBin, "lease", "release", "--lease", lease, "--gateway", gwURL, "--token", agent)
	waitWebBridgeResourceState(t, gwURL, admin, "mac1", "browser:webbridge:work", "quarantined")
	assertCloseSessionMode(t, capture, bareLeaseID(lease)+":work", `"explicit"`)

	// 原持有者无法自解：release 原因的隔离不在 restart/expired 自解白名单。
	runCLIErr(t, "CONFLICT", "lease", "clear-quarantine", "--lease", lease, "--gateway", gwURL, "--token", agent)

	clearRaw := runCLI(t, aruBin, "admin", "device", "clear", "--name", "mac1", "--gateway", gwURL, "--token", admin)
	if !strings.Contains(string(clearRaw), "browser:webbridge:work") {
		t.Fatalf("admin clear=%s", clearRaw)
	}
	waitWebBridgeResourceState(t, gwURL, admin, "mac1", "browser:webbridge:work", "")
	again := waitAvailableAgain(t, gwURL, agent, "mac1", "browser:webbridge:work")
	reheld := runCLI(t, aruBin, "call", "--lease", again, "--resource", "browser:webbridge:work",
		"--tool", "snapshot", "--params", `{}`, "--call-id", "c_reload_rehold",
		"--gateway", gwURL, "--token", agent)
	if !strings.Contains(string(reheld), `"status":"SUCCEEDED"`) {
		t.Fatalf("re-acquired call=%s", reheld)
	}
	runCLI(t, aruBin, "lease", "release", "--lease", again, "--gateway", gwURL, "--token", agent)
	waitWebBridgeResourceState(t, gwURL, admin, "mac1", "browser:webbridge:work", "")
}

// assertCloseSessionMode 断言捕获文件中指定 session 的 close_session 请求体
// args.mode 等于 want（跨发布边界：节点实际发往守护进程的 JSON）。
func assertCloseSessionMode(t *testing.T, capture, session, want string) {
	t.Helper()
	body, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, line := range strings.Split(strings.TrimSpace(string(body)), "\n") {
		var req struct {
			Action  string                     `json:"action"`
			Args    map[string]json.RawMessage `json:"args"`
			Session string                     `json:"session"`
		}
		if json.Unmarshal([]byte(line), &req) != nil || req.Action != "close_session" || req.Session != session {
			continue
		}
		found = true
		if got := string(req.Args["mode"]); got != want {
			t.Fatalf("close_session args.mode=%s want %s (captured body %s)", got, want, line)
		}
	}
	if !found {
		t.Fatalf("no close_session for session %s in %s", session, capture)
	}
}
