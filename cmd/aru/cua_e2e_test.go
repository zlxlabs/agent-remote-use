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

// TestCuaE2E 用真实 aru 二进制、真实网关和节点加假 cua CLI 走通：
// cua.json 挂上 desktop:cua → 申请 → 调用（session 注入、截图下载）→ 归还清理。
// 断言假 CLI 实际收到的 argv，不只测内部结构体。
func TestCuaE2E(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	if admin == "" {
		t.Fatal("empty admin token")
	}

	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", dir)
	addr := startAndWait(t, gw, "listening on ")
	gwURL := "http://" + addr

	agentRaw := runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "u1", "--resources", "mac1:desktop:cua", "--gateway", gwURL, "--token", admin)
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
	fakeBin := filepath.Join(fakeDir, "cua-driver")
	argvFile := filepath.Join(fakeDir, "argv.bin")
	socket := filepath.Join(fakeDir, "cua.sock")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--version\" ]; then echo \"cua-driver 0.41.2 (fake for tests)\"; exit 0; fi\n" +
		"if [ \"$1\" != \"call\" ]; then echo \"unknown subcommand $1\" >&2; exit 64; fi\n" +
		"printf '%s\\0' \"$@\" >> \"" + argvFile + "\"\n" +
		"tool=\"$2\"; json=\"$3\"\n" +
		"case \"$json\" in *'\"from_zoom\"'*|*'\"launch_app\"'*|*'\"bring_to_front\"'*|*'\"delivery_auto\"'*) echo \"undeclared field\" >&2; exit 2 ;; esac\n" +
		"case \"$tool\" in get_window_state) ;; *) case \"$json\" in *'\"screenshot_out_file\"'*) echo \"undeclared field\" >&2; exit 2 ;; esac ;; esac\n" +
		"case \"$tool\" in\n" +
		"  list_apps|list_windows) echo '{\"apps\":[],\"windows\":[]}'; exit 0 ;;\n" +
		"  get_window_state)\n" +
		"    out=$(printf '%s' \"$json\" | sed -n 's/.*\"screenshot_out_file\":\"\\([^\"]*\\)\".*/\\1/p')\n" +
		"    if [ -n \"$out\" ]; then printf 'PNG-BYTES-01' > \"$out\"; printf '{\"pid\":1,\"window_id\":2,\"file_path\":\"%s\"}' \"$out\"; else echo '{\"pid\":1,\"window_id\":2}'; fi\n" +
		"    exit 0 ;;\n" +
		"  click|type_text|set_value|press_key|hotkey|scroll) echo '{\"effect\":\"confirmed\",\"route\":\"accessibility\"}'; exit 0 ;;\n" +
		"  end_session) echo '{\"active\":false}'; exit 0 ;;\n" +
		"  *) echo \"unknown tool $tool\" >&2; exit 64 ;;\n" +
		"esac\n"
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	// 假上游对未声明的子命令直接失败（形状来自真实 CLI 的固定版本）。
	if err := exec.Command(fakeBin, "serve").Run(); err == nil {
		t.Fatal("fake cua-driver accepted undeclared subcommand")
	}

	nodeDir := t.TempDir()
	cuaCfg, err := json.Marshal(map[string]string{"bin": fakeBin, "socket": socket, "version": "0.41.2"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nodeDir, "cua.json"), cuaCfg, 0o600); err != nil {
		t.Fatal(err)
	}
	nd := exec.Command(aruBin, "node", "run",
		"--gateway", gwURL, "--token", devOut.Token, "--device", "mac1",
		"--data-dir", nodeDir)
	startAndWait(t, nd, "connected boot_id=")
	waitCLIStatus(t, gwURL, admin, "mac1", "online")

	toolsRaw := runCLI(t, aruBin, "device", "tools", "--device", "mac1", "--resource", "desktop:cua", "--gateway", gwURL, "--token", agentOut.Token)
	var toolsOut struct {
		Adapter string `json:"adapter"`
		Tools   []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(toolsRaw, &toolsOut); err != nil {
		t.Fatal(err, string(toolsRaw))
	}
	if toolsOut.Adapter != "cua" {
		t.Fatalf("adapter=%s body=%s", toolsOut.Adapter, toolsRaw)
	}
	if len(toolsOut.Tools) != 9 {
		t.Fatalf("tools=%d body=%s", len(toolsOut.Tools), toolsRaw)
	}

	leaseRaw := runCLI(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--resource", "desktop:cua", "--gateway", gwURL, "--token", agentOut.Token)
	var leaseOut struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(leaseRaw, &leaseOut); err != nil {
		t.Fatal(err, string(leaseRaw))
	}
	leaseSession := "aru-" + strings.SplitN(leaseOut.LeaseID, ".", 2)[0]

	// 未声明的动作网关按声明默认拒绝。
	dragOut, dragErr := exec.Command(aruBin, "call",
		"--lease", leaseOut.LeaseID, "--resource", "desktop:cua", "--tool", "drag",
		"--params", "{}", "--call-id", "c_cua_drag",
		"--gateway", gwURL, "--token", agentOut.Token).CombinedOutput()
	if dragErr == nil && bytes.Contains(dragOut, []byte(`"status":"SUCCEEDED"`)) {
		t.Fatalf("undeclared drag must fail: %s", dragOut)
	}

	sessionCall := runCLI(t, aruBin, "call",
		"--lease", leaseOut.LeaseID, "--resource", "desktop:cua", "--tool", "set_value",
		"--params", `{"session":"stolen","value":"x","element_token":"s1:1"}`, "--call-id", "c_cua_session",
		"--gateway", gwURL, "--token", agentOut.Token)
	var sessionOut struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(sessionCall, &sessionOut)
	if bytes.Contains(sessionCall, []byte(`"status":"SUCCEEDED"`)) || !strings.HasPrefix(sessionOut.Error, "BAD_REQUEST") {
		t.Fatalf("agent session should be rejected: %s", sessionCall)
	}
	pathCall := runCLI(t, aruBin, "call",
		"--lease", leaseOut.LeaseID, "--resource", "desktop:cua", "--tool", "get_window_state",
		"--params", `{"pid":1,"window_id":2,"screenshot_out_file":"/tmp/steal.png"}`, "--call-id", "c_cua_path",
		"--gateway", gwURL, "--token", agentOut.Token)
	var pathOut struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(pathCall, &pathOut)
	if bytes.Contains(pathCall, []byte(`"status":"SUCCEEDED"`)) || !strings.HasPrefix(pathOut.Error, "BAD_REQUEST") {
		t.Fatalf("agent screenshot path should be rejected: %s", pathCall)
	}

	callRaw := runCLI(t, aruBin, "call",
		"--lease", leaseOut.LeaseID, "--resource", "desktop:cua", "--tool", "list_windows",
		"--params", `{"on_screen_only":true}`, "--call-id", "c_cua_list",
		"--gateway", gwURL, "--token", agentOut.Token)
	var listCallOut struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(callRaw, &listCallOut); err != nil {
		t.Fatal(err, string(callRaw))
	}
	if listCallOut.Status != "SUCCEEDED" {
		t.Fatalf("list_windows status=%s body=%s", listCallOut.Status, callRaw)
	}

	callRaw = runCLI(t, aruBin, "call",
		"--lease", leaseOut.LeaseID, "--resource", "desktop:cua", "--tool", "type_text",
		"--params", `{"text":"a&b\"c\nd中文-e","delivery_mode":"background"}`, "--call-id", "c_cua_type",
		"--gateway", gwURL, "--token", agentOut.Token)
	var callOut struct {
		Status string `json:"status"`
		Error  string `json:"error"`
	}
	if err := json.Unmarshal(callRaw, &callOut); err != nil {
		t.Fatal(err, string(callRaw))
	}
	if callOut.Status != "SUCCEEDED" {
		t.Fatalf("type_text status=%s body=%s", callOut.Status, callRaw)
	}

	screenshotRaw := runCLI(t, aruBin, "call",
		"--lease", leaseOut.LeaseID, "--resource", "desktop:cua", "--tool", "get_window_state",
		"--params", `{"pid":1,"window_id":2,"include_screenshot":true}`, "--call-id", "c_cua_shot",
		"--gateway", gwURL, "--token", agentOut.Token)
	var shotOut struct {
		Status string          `json:"status"`
		Error  string          `json:"error"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(screenshotRaw, &shotOut); err != nil {
		t.Fatal(err, string(screenshotRaw))
	}
	if shotOut.Status != "SUCCEEDED" {
		t.Fatalf("screenshot status=%s error=%s body=%s", shotOut.Status, shotOut.Error, screenshotRaw)
	}
	var shotResult struct {
		ScreenshotFilePath string `json:"screenshot_file_path"`
	}
	if err := json.Unmarshal(shotOut.Result, &shotResult); err != nil {
		t.Fatal(err, string(shotOut.Result))
	}
	if !strings.HasPrefix(shotResult.ScreenshotFilePath, "f_") {
		t.Fatalf("screenshot_file_path = %q, want returned file ID (result=%s)", shotResult.ScreenshotFilePath, shotOut.Result)
	}
	downloadPath := filepath.Join(t.TempDir(), "shot.png")
	runCLI(t, aruBin, "file", "get", shotResult.ScreenshotFilePath, "--out", downloadPath, "--lease", leaseOut.LeaseID, "--gateway", gwURL, "--token", agentOut.Token)
	downloaded, err := os.ReadFile(downloadPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(downloaded) != "PNG-BYTES-01" {
		t.Fatalf("downloaded screenshot = %q", downloaded)
	}

	calls := recordedCalls(t, argvFile)
	typed := findCall(t, calls, "type_text")
	var typeParams struct {
		Session string `json:"session"`
		Text    string `json:"text"`
	}
	if err := json.Unmarshal([]byte(typed), &typeParams); err != nil {
		t.Fatal(err, typed)
	}
	if typeParams.Session != leaseSession {
		t.Fatalf("type_text session=%q want %q", typeParams.Session, leaseSession)
	}
	if typeParams.Text != "a&b\"c\nd中文-e" {
		t.Fatalf("type_text text=%q", typeParams.Text)
	}
	shot := findCall(t, calls, "get_window_state")
	var shotParams struct {
		Session           string `json:"session"`
		ScreenshotOutFile string `json:"screenshot_out_file"`
	}
	if err := json.Unmarshal([]byte(shot), &shotParams); err != nil {
		t.Fatal(err, shot)
	}
	if shotParams.Session != leaseSession {
		t.Fatalf("screenshot session=%q want %q", shotParams.Session, leaseSession)
	}
	if !strings.HasPrefix(shotParams.ScreenshotOutFile, filepath.Join(nodeDir, "leases", strings.SplitN(leaseOut.LeaseID, ".", 2)[0])+string(filepath.Separator)+"capture-") {
		t.Fatalf("screenshot path=%q want under lease dir %s", shotParams.ScreenshotOutFile, filepath.Join(nodeDir, "leases", strings.SplitN(leaseOut.LeaseID, ".", 2)[0]))
	}
	if _, err := os.Stat(shotParams.ScreenshotOutFile); err != nil {
		t.Fatalf("daemon-written screenshot missing: %v", err)
	}
	listApps := findCall(t, calls, "list_windows")
	var listParams struct {
		Session string `json:"session"`
	}
	if err := json.Unmarshal([]byte(listApps), &listParams); err != nil {
		t.Fatal(err, listApps)
	}
	if listParams.Session != leaseSession {
		t.Fatalf("list_windows session=%q", listParams.Session)
	}

	runCLI(t, aruBin, "lease", "release", "--lease", leaseOut.LeaseID, "--gateway", gwURL, "--token", agentOut.Token)
	endSessionRecorded := func() bool {
		for _, c := range recordedCalls(t, argvFile) {
			toolName, jsonArg, _ := strings.Cut(c, " ")
			if toolName == "end_session" {
				var m struct {
					Session string `json:"session"`
				}
				if err := json.Unmarshal([]byte(jsonArg), &m); err == nil && m.Session == leaseSession {
					return true
				}
			}
		}
		return false
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if endSessionRecorded() {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !endSessionRecorded() {
		state, stateErr := exec.Command(aruBin, "admin", "lease", "get", "--lease", leaseOut.LeaseID, "--gateway", gwURL, "--token", admin).CombinedOutput()
		recorded, _ := os.ReadFile(argvFile)
		t.Fatalf("end_session not recorded; lease=%s err=%v status=%s argv=%q", strings.TrimSpace(string(state)), stateErr,
			strings.TrimSpace(string(runCLI(t, aruBin, "status", "--gateway", gwURL, "--token", admin))), recorded)
	}
}

// recordedCalls 把假 CLI 追加记录的 NUL 分隔 argv 流重组为每次调用的
// [tool, json] 对（--socket 对由分隔符结构推回）。
func recordedCalls(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	parts := bytes.Split(bytes.TrimRight(raw, "\x00"), []byte{0})
	var out []string
	i := 0
	for i < len(parts) {
		if string(parts[i]) != "call" {
			t.Fatalf("argv stream at %d is %q, want call", i, parts[i])
		}
		if i+2 >= len(parts) {
			t.Fatalf("truncated argv stream: %q", parts)
		}
		out = append(out, string(parts[i+1])+" "+string(parts[i+2]))
		i += 3
		if i < len(parts) && string(parts[i]) == "--socket" {
			i += 2
		}
	}
	return out
}

func findCall(t *testing.T, calls []string, tool string) string {
	t.Helper()
	for _, c := range calls {
		toolName, jsonArg, _ := strings.Cut(c, " ")
		if toolName == tool {
			return jsonArg
		}
	}
	t.Fatalf("no recorded call for %s in %v", tool, calls)
	return ""
}

func waitForCondition(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for i := 0; i < 100; i++ {
		if cond() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("condition not reached: %s", what)
}

const cuaPendingJSON = `{"code":"session_cleanup_pending","cleanup_in_progress":true,"cleanup_complete":false,"failed_hooks":[],"session":"pending"}`

// startCuaCleanupEnv 起网关、设备、节点（cua.json 指向假 cua CLI）。假 CLI
// 形状来自真实 CLI 固定版本（--version、permissions status、call，其余拒绝）；
// endSessionSnippet 是 end_session 分支的 shell 逻辑（$c 为调用计数）。
// 返回网关地址、管理员/Agent 令牌、节点目录与 argv 录制文件。
func startCuaCleanupEnv(t *testing.T, endSessionSnippet string) (gwURL, admin, agent, nodeDir, argvFile, countFile string) {
	t.Helper()
	dir := t.TempDir()
	admin = strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	if admin == "" {
		t.Fatal("empty admin token")
	}
	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", dir)
	gwURL = "http://" + startAndWait(t, gw, "listening on ")

	agentRaw := runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "u1", "--resources", "mac1:desktop:cua", "--gateway", gwURL, "--token", admin)
	var agentOut struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal([]byte(agentRaw), &agentOut); err != nil {
		t.Fatal(err, string(agentRaw))
	}
	agent = agentOut.Token
	devRaw := runCLI(t, aruBin, "admin", "device", "add", "--name", "mac1", "--gateway", gwURL, "--token", admin)
	var devOut struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal([]byte(devRaw), &devOut); err != nil {
		t.Fatal(err, string(devRaw))
	}

	fakeDir := t.TempDir()
	fakeBin := filepath.Join(fakeDir, "cua-driver")
	argvFile = filepath.Join(fakeDir, "argv.bin")
	countFile = filepath.Join(fakeDir, "end_session_count")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--version\" ]; then echo \"cua-driver 0.41.2 (fake for tests)\"; exit 0; fi\n" +
		"if [ \"$1\" = permissions ] && [ \"$2\" = status ]; then echo 'Accessibility:    ✅ granted'; exit 0; fi\n" +
		"if [ \"$1\" != \"call\" ]; then echo \"unknown subcommand $1\" >&2; exit 64; fi\n" +
		"printf '%s\\0' \"$@\" >> \"" + argvFile + "\"\n" +
		"if [ \"$2\" = \"end_session\" ]; then\n" +
		"  c=$(cat \"" + countFile + "\" 2>/dev/null || echo 0); c=$((c+1)); echo \"$c\" > \"" + countFile + "\"\n" +
		endSessionSnippet + "\n" +
		"fi\n" +
		"echo '{\"apps\":[],\"windows\":[]}'\n"
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	nodeDir = t.TempDir()
	cuaCfg, err := json.Marshal(map[string]string{"bin": fakeBin, "version": "0.41.2"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nodeDir, "cua.json"), cuaCfg, 0o600); err != nil {
		t.Fatal(err)
	}
	nd := exec.Command(aruBin, "node", "run",
		"--gateway", gwURL, "--token", devOut.Token, "--device", "mac1",
		"--data-dir", nodeDir)
	startAndWait(t, nd, "connected boot_id=")
	waitCLIStatus(t, gwURL, admin, "mac1", "online")
	return gwURL, admin, agent, nodeDir, argvFile, countFile
}

func acquireDesktopLease(t *testing.T, gwURL, agent string) string {
	t.Helper()
	leaseRaw := runCLI(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--resource", "desktop:cua", "--gateway", gwURL, "--token", agent)
	var leaseOut struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal([]byte(leaseRaw), &leaseOut); err != nil || leaseOut.LeaseID == "" {
		t.Fatal(err, string(leaseRaw))
	}
	return leaseOut.LeaseID
}

// TestCuaE2ECleanupPendingThenConfirmed 归还遇到 session_cleanup_pending：
// 假 CLI 先回两次 pending 再回 active:false，归还成功，资源回可用；断言实际
// 发给上游的 end_session argv 都带本租约会话且共调用三次（确认读取，非重发动作）。
func TestCuaE2ECleanupPendingThenConfirmed(t *testing.T) {
	t.Parallel()
	gwURL, admin, agent, _, argvFile, countFile := startCuaCleanupEnv(t,
		`if [ "$c" -le 2 ]; then echo '`+cuaPendingJSON+`'; exit 1; fi; echo '{"session":"aru-end","active":false}'; exit 0`)
	leaseID := acquireDesktopLease(t, gwURL, agent)
	leaseSession := "aru-" + strings.SplitN(leaseID, ".", 2)[0]

	runCLI(t, aruBin, "lease", "release", "--lease", leaseID, "--gateway", gwURL, "--token", agent)

	deadline := time.Now().Add(30 * time.Second)
	for {
		countRaw, _ := os.ReadFile(countFile)
		count, _ := strconv.Atoi(strings.TrimSpace(string(countRaw)))
		if count >= 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("cleanup not confirmed: count=%d argv=%q", count, recordedCalls(t, argvFile))
		}
		time.Sleep(200 * time.Millisecond)
	}
	// 计数到 3 只说明节点确认了清理；资源回可用由网关落库决定（清掉
	// desktop:cua 的 draining 状态行，无行即可授），负载下两者之间有窗口。
	// 等网关 status 将 desktop:cua 标为 available 或不再列出再申请，避免
	// 第二次 acquire 撞 BUSY draining。
	deadline = time.Now().Add(30 * time.Second)
	for {
		status := runCLI(t, aruBin, "status", "--gateway", gwURL, "--token", admin)
		if statusResourceAvailable(status, "mac1", "desktop:cua") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("desktop:cua not releasable after cleanup confirmed: %s", status)
		}
		time.Sleep(300 * time.Millisecond)
	}
	second := acquireDesktopLease(t, gwURL, agent)
	if second == "" || second == leaseID {
		t.Fatalf("second acquire got %q", second)
	}
	runCLI(t, aruBin, "lease", "release", "--lease", second, "--gateway", gwURL, "--token", agent)

	calls := recordedCalls(t, argvFile)
	bySession := map[string]int{}
	for _, c := range calls {
		toolName, jsonArg, _ := strings.Cut(c, " ")
		if toolName != "end_session" {
			continue
		}
		var m struct {
			Session string `json:"session"`
		}
		if err := json.Unmarshal([]byte(jsonArg), &m); err != nil {
			t.Fatal(err, c)
		}
		bySession[m.Session]++
	}
	// 第二个租约的归还清理是异步的，这里只断言本卡验收点：首个租约
	// 恰好三次 end_session（两次 pending 确认 + 一次 active:false）。
	if bySession[leaseSession] != 3 {
		t.Fatalf("first lease end_session calls=%d want 3 (argv=%v)", bySession[leaseSession], calls)
	}
}

// TestCuaE2ECleanupPendingTimeoutQuarantines 归还时守护进程持续 pending：
// 有界确认（默认 10 秒）超时后归还失败，desktop:cua 按现有机制进隔离。
func TestCuaE2ECleanupPendingTimeoutQuarantines(t *testing.T) {
	t.Parallel()
	gwURL, admin, agent, _, _, _ := startCuaCleanupEnv(t,
		`echo '`+cuaPendingJSON+`'; exit 1`)
	leaseID := acquireDesktopLease(t, gwURL, agent)

	runCLI(t, aruBin, "lease", "release", "--lease", leaseID, "--gateway", gwURL, "--token", agent)

	deadline := time.Now().Add(45 * time.Second)
	for {
		status := runCLI(t, aruBin, "status", "--gateway", gwURL, "--token", admin)
		if state, ok := statusResourceState(status, "mac1", "desktop:cua"); ok && state == "quarantined" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("desktop:cua not quarantined after pending timeout: %s", status)
		}
		time.Sleep(300 * time.Millisecond)
	}
}
