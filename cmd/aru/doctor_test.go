package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/node"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// fakeDoctorRunner 记录每次收到的完整 argv，返回注入的输出与错误；doctor 的
// 外部命令边界断言只认 argv，不碰真实 launchctl/systemctl/powershell/pmset。
type fakeDoctorRunner struct {
	calls [][]string
	out   []byte
	err   error
}

func (f *fakeDoctorRunner) Run(name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, append([]string{name}, args...))
	return f.out, f.err
}

func doctorTestEnv(t *testing.T) (home, configDir, dataDir string) {
	t.Helper()
	home = t.TempDir()
	configDir = t.TempDir()
	dataDir = t.TempDir()
	// HOME 同步隔离：已安装服务定义（LaunchAgent plist / systemd unit）从
	// 主目录定位，不隔离的话开发机真实安装的定义会混进测试。
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", configDir)
	t.Setenv("XDG_DATA_HOME", dataDir)
	return home, configDir, dataDir
}

func writeDoctorControlFixture(t *testing.T, configDir string) controlConfigFile {
	t.Helper()
	cfg := controlConfigFile{
		Gateway:    "https://10.7.0.1:8443",
		GatewayPin: "sha256:" + strings.Repeat("ab", 32),
		TokenFile:  filepath.Join(configDir, "aru", "agent.token"),
	}
	if err := os.MkdirAll(configDir+"/aru", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.TokenFile, []byte("aru-agent-secret-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeControlConfig(filepath.Join(configDir, "aru", "config.json"), cfg); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// writeDoctorPermissionsFixture 用节点写侧的同一结构体（PermissionStateFile
// 是 permissionFile 的别名）生成 permissions.json 字节，与
// writePermissionFile 的序列化形状同源，不手写 JSON。
func writeDoctorPermissionsFixture(t *testing.T, nodeDir string, f node.PermissionStateFile) {
	t.Helper()
	raw, err := json.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nodeDir, "permissions.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeDoctorNodeFixture(t *testing.T, xdgDataDir string) *node.NodeConfigFile {
	t.Helper()
	// DefaultNodeDataDir 在 XDG_DATA_HOME 下还有 aru/node 两层，与 join 的
	// 现有约定一致；node.json 必须写进同一解析路径才能被角色判定发现。
	cfg := node.NodeConfigFile{
		Gateway: "https://10.7.0.1:8443", GatewayPin: "sha256:" + strings.Repeat("cd", 32),
		Device: "win1",
	}
	if err := node.WriteNodeConfig(filepath.Join(xdgDataDir, "aru", "node"), cfg, "aru-node-secret-token"); err != nil {
		t.Fatal(err)
	}
	return &cfg
}

func doctorFakeStatusBody(name, status, protoVersion string, resources int) json.RawMessage {
	rows := make([]map[string]any, 0, resources)
	for i := 0; i < resources; i++ {
		rows = append(rows, map[string]any{"resource": "desktop:agent-desktop", "state": "available"})
	}
	raw, err := json.Marshal(map[string]any{"devices": []map[string]any{{
		"name": name, "status": status, "protocol_version": protoVersion, "resources": rows,
	}}})
	if err != nil {
		panic(err)
	}
	return raw
}

func TestDoctorNoRolePrintsOnboardingHint(t *testing.T) {
	doctorTestEnv(t)
	_, err := runDoctorReport(newDoctorDeps(), doctorOptions{})
	if !errors.Is(err, errNoDoctorRole) || !strings.Contains(err.Error(), "aru up 或 aru join") {
		t.Fatalf("err=%v, want onboarding hint error", err)
	}
}

func TestDoctorGatewayServiceCheckArgvPerPlatform(t *testing.T) {
	cases := []struct {
		goos    string
		uid     string
		wantArg []string
	}{
		{"darwin", "501", []string{"launchctl", "print", "gui/501/" + gatewayServiceLabel}},
		{"linux", "", []string{"systemctl", "--user", "is-active", gatewayServiceName}},
	}
	for _, tc := range cases {
		t.Run(tc.goos, func(t *testing.T) {
			_, configDir, _ := doctorTestEnv(t)
			writeDoctorControlFixture(t, configDir)
			runner := &fakeDoctorRunner{}
			deps := newDoctorDeps()
			deps.goos = tc.goos
			deps.run = runner
			deps.uid = func() (string, error) { return tc.uid, nil }
			deps.gatewayStatus = func(string, string, string) (json.RawMessage, error) {
				return doctorFakeStatusBody("mac1", "online", proto.ProtocolVersion, 1), nil
			}
			rep, err := runDoctorReport(deps, doctorOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if !equalStrings(runner.calls[0], tc.wantArg) {
				t.Fatalf("argv=%v, want %v", runner.calls[0], tc.wantArg)
			}
			first := rep.Checks[0]
			if first.Name != "gateway-service" || first.Status != "ok" {
				t.Fatalf("check=%+v, want ok gateway-service", first)
			}
		})
	}
	// 服务未加载时记 warn 且附下一步命令，不进 failed_count。
	t.Run("darwin not loaded", func(t *testing.T) {
		_, configDir, _ := doctorTestEnv(t)
		writeDoctorControlFixture(t, configDir)
		runner := &fakeDoctorRunner{err: errors.New("Could not find service")}
		deps := newDoctorDeps()
		deps.goos = "darwin"
		deps.run = runner
		deps.uid = func() (string, error) { return "501", nil }
		deps.gatewayStatus = func(string, string, string) (json.RawMessage, error) {
			return doctorFakeStatusBody("mac1", "online", proto.ProtocolVersion, 1), nil
		}
		rep, err := runDoctorReport(deps, doctorOptions{})
		if err != nil {
			t.Fatal(err)
		}
		ck := rep.Checks[0]
		if ck.Status != "warn" || !strings.Contains(ck.Next, "aru up --install") {
			t.Fatalf("check=%+v, want warn with aru up --install next", ck)
		}
		if rep.Failed != 0 {
			t.Fatalf("failed=%d, want 0 (warn does not fail)", rep.Failed)
		}
	})
	// windows 控制端没有服务形态：只记 warn 跳过。
	t.Run("windows skip", func(t *testing.T) {
		_, configDir, _ := doctorTestEnv(t)
		writeDoctorControlFixture(t, configDir)
		deps := newDoctorDeps()
		deps.goos = "windows"
		rep, err := runDoctorReport(deps, doctorOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if rep.Checks[0].Status != "warn" {
			t.Fatalf("check=%+v, want warn", rep.Checks[0])
		}
	})
}

func TestDoctorNodeServiceCheckArgvPerPlatform(t *testing.T) {
	cases := []struct {
		goos    string
		wantArg []string
		want    string
	}{
		{"darwin", []string{"launchctl", "print", "gui/501/" + doctorNodeServiceLabel}, "ok"},
		{"linux", []string{"systemctl", "--user", "is-active", doctorNodeServiceUnit}, "ok"},
		{"windows", nil, "ok"}, // 派生名依赖 XDG_DATA_HOME（doctorTestEnv 设置），循环体内构造
	}
	for _, tc := range cases {
		t.Run(tc.goos, func(t *testing.T) {
			_, _, dataDir := doctorTestEnv(t)
			writeDoctorNodeFixture(t, dataDir)
			probeCall := 0
			var runner *fakeDoctorSeqRunner
			if tc.goos == "windows" {
				// doctor 先经 locator 定位 node.json：legacy 探测（查询失败含任务
				// 名按不在册）→ 派生名查询失败回落默认目录；随后 runNodeChecks
				// 再探测 legacy（不在册）与任务状态（第 4 次调用）。
				runner = &fakeDoctorSeqRunner{
					errs: doctorWindowsTaskAbsentSeq(t),
					outs: [][]byte{nil, nil, nil, []byte("Running\n")},
				}
				probeCall = 3
			} else {
				runner = &fakeDoctorSeqRunner{outs: [][]byte{[]byte("Running\n")}}
			}
			deps := newDoctorDeps()
			deps.goos = tc.goos
			deps.run = runner
			deps.uid = func() (string, error) { return "501", nil }
			deps.gatewayReach = func(string, string) error { return nil }
			rep, err := runDoctorReport(deps, doctorOptions{})
			if err != nil {
				t.Fatal(err)
			}
			wantArg := tc.wantArg
			if tc.goos == "windows" {
				wantArg = []string{"powershell", "-NoProfile", "-NonInteractive", "-Command",
					"(Get-ScheduledTask -TaskName '" + doctorWindowsDerivedTaskName(t) + "').State"}
			}
			if !equalStrings(runner.calls[probeCall], wantArg) {
				t.Fatalf("argv=%v, want %v", runner.calls[probeCall], wantArg)
			}
			if rep.Checks[0].Name != "node-service" || rep.Checks[0].Status != tc.want {
				t.Fatalf("check=%+v", rep.Checks[0])
			}
		})
	}
	// 计划任务存在但没在 Running（Ready）：记 warn，不把 XML 细节当判据。
	t.Run("windows ready not running", func(t *testing.T) {
		_, _, dataDir := doctorTestEnv(t)
		writeDoctorNodeFixture(t, dataDir)
		runner := &fakeDoctorSeqRunner{
			errs: doctorWindowsTaskAbsentSeq(t),
			outs: [][]byte{nil, nil, nil, []byte("Ready\n")},
		}
		deps := newDoctorDeps()
		deps.goos = "windows"
		deps.run = runner
		deps.gatewayReach = func(string, string) error { return nil }
		rep, err := runDoctorReport(deps, doctorOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if rep.Checks[0].Status != "warn" {
			t.Fatalf("check=%+v, want warn", rep.Checks[0])
		}
	})
}

// doctorWindowsTaskAbsentSeq 生成 windows doctor 只读探测的三条 schtasks
// 不在册错误（locator legacy、locator 派生名、runNodeChecks legacy），形状
// 对齐真实 schtasks：非零退出且输出含任务名（windowsTaskQueryMissing 的
// 分态判据）。
func doctorWindowsTaskAbsentSeq(t *testing.T) []error {
	t.Helper()
	missing := func(name string) error {
		return fmt.Errorf("schtasks: exit status 1.\nERROR: The scheduled task \"%s\" does not exist.", name)
	}
	return []error{missing("aru-node"), missing(doctorWindowsDerivedTaskName(t)), missing("aru-node")}
}

// doctorWindowsDerivedTaskName 返回默认数据目录 node.json 派生的任务名：
// doctor 无显式 --config 时按它查询，服务状态探测也用同一名字。
func doctorWindowsDerivedTaskName(t *testing.T) string {
	t.Helper()
	defaultDir, err := node.DefaultNodeDataDir()
	if err != nil {
		t.Fatal(err)
	}
	return node.WindowsNodeTaskName(filepath.Join(defaultDir, node.NodeConfigFilename))
}

func equalStrings(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func TestDoctorListenAddrsCheck(t *testing.T) {
	_, _, dataDir := doctorTestEnv(t)
	gatewayDir := filepath.Join(dataDir, "aru", "gateway")
	cand := netip.MustParseAddr("10.7.0.5")
	cases := []struct {
		name   string
		addrs  []string
		status string
	}{
		{"on nic", []string{"https://10.7.0.5:8443"}, "ok"},
		{"drifted", []string{"https://10.7.0.5:8443", "https://192.168.1.99:8443"}, "warn"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(controlListenFile{
				Listen: []string{"10.7.0.5:8443"}, Addrs: tc.addrs,
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(gatewayDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(gatewayDir, "listen.json"), raw, 0o600); err != nil {
				t.Fatal(err)
			}
			deps := newDoctorDeps()
			deps.goos = "linux"
			deps.run = &fakeDoctorRunner{err: errors.New("inactive")}
			deps.candidateIPv4s = func() ([]netip.Addr, error) { return []netip.Addr{cand}, nil }
			ck := checkListenAddrs(deps)
			if ck.Status != tc.status {
				t.Fatalf("check=%+v, want %s", ck, tc.status)
			}
		})
	}
	t.Run("missing listen.json", func(t *testing.T) {
		doctorTestEnv(t)
		deps := newDoctorDeps()
		deps.goos = "linux"
		deps.run = &fakeDoctorRunner{}
		ck := checkListenAddrs(deps)
		if ck.Status != "warn" || !strings.Contains(ck.Next, "aru up --install") {
			t.Fatalf("check=%+v, want warn with next", ck)
		}
	})
}

func TestDoctorGatewayStatusClassification(t *testing.T) {
	doctorTestEnv(t)
	configDir := t.TempDir()
	cfg := writeDoctorControlFixture(t, configDir)
	cases := []struct {
		name       string
		body       json.RawMessage
		err        error
		wantStatus string
		wantIn     string
	}{
		{"pin mismatch", nil, &proto.Error{Code: proto.GATEWAY_PIN_MISMATCH, Message: "no"},
			"fail", "pin 不匹配"},
		{"unreachable", nil, errors.New("dial tcp: connection refused"), "fail", "连接失败"},
		{"unauthorized", nil, &proto.Error{Code: proto.UNAUTHORIZED}, "fail", "令牌被拒"},
		{"device version mismatch", doctorFakeStatusBody("mac1", "online", "3", 1), nil,
			"fail", "协议版本"},
		{"ok", doctorFakeStatusBody("mac1", "online", proto.ProtocolVersion, 2), nil, "ok", "1 台设备"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deps := newDoctorDeps()
			deps.goos = "linux"
			deps.run = &fakeDoctorRunner{err: errors.New("inactive")}
			deps.gatewayStatus = func(string, string, string) (json.RawMessage, error) {
				return tc.body, tc.err
			}
			rep := &doctorReport{}
			runControllerChecks(deps, &cfg, filepath.Join(configDir, "aru", "config.json"), rep)
			ck := rep.Checks[2]
			if ck.Name != "gateway-status" || ck.Status != tc.wantStatus {
				t.Fatalf("check=%+v, want %s gateway-status", ck, tc.wantStatus)
			}
			if !strings.Contains(ck.Detail, tc.wantIn) {
				t.Fatalf("detail=%q, want contains %q", ck.Detail, tc.wantIn)
			}
		})
	}
}

func TestDoctorNodePermissionsReadsStateFile(t *testing.T) {
	doctorTestEnv(t)
	nodeDir := t.TempDir()
	cases := []struct {
		name       string
		file       *node.PermissionStateFile
		wantStatus string
		wantIn     string
	}{
		{"ready", &node.PermissionStateFile{Items: map[string]string{
			"accessibility": "granted", "screen_recording": "granted"}, Ready: true}, "ok", "accessibility=granted"},
		{"not ready", &node.PermissionStateFile{Items: map[string]string{
			"accessibility": "denied", "screen_recording": "granted"}, Ready: false}, "fail", "accessibility=denied"},
		{"error overrides ready", &node.PermissionStateFile{Items: map[string]string{
			"accessibility": "granted", "screen_recording": "granted"}, Ready: true, Error: "permissions exited with rc=7"}, "fail", "桌面授权检测失败"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			writeDoctorPermissionsFixture(t, nodeDir, *tc.file)
			deps := newDoctorDeps()
			deps.goos = "darwin"
			ck := checkNodePermissions(deps, nodeDir)
			if ck.Status != tc.wantStatus || !strings.Contains(ck.Detail, tc.wantIn) {
				t.Fatalf("check=%+v, want %s containing %q", ck, tc.wantStatus, tc.wantIn)
			}
			if !tc.file.Ready && !strings.Contains(ck.Detail, node.PermissionDeniedHint) {
				t.Fatalf("not-ready detail=%q, want shared refusal hint %q", ck.Detail, node.PermissionDeniedHint)
			}
		})
	}
	t.Run("missing file warns", func(t *testing.T) {
		os.Remove(filepath.Join(nodeDir, "permissions.json"))
		deps := newDoctorDeps()
		deps.goos = "darwin"
		ck := checkNodePermissions(deps, nodeDir)
		if ck.Status != "warn" || !strings.Contains(ck.Next, "aru node request-permissions") {
			t.Fatalf("check=%+v, want warn with request-permissions next", ck)
		}
	})
}

func TestDoctorNodeSleepCheckArgvAndValues(t *testing.T) {
	cases := []struct {
		name   string
		out    []byte
		err    error
		status string
		wantIn string
	}{
		{"sleep 0 ok", []byte(" System sleep settings (disk held by powerd):\n  sleep                0\n"), nil, "ok", "sleep=0"},
		{"sleep 10 warn", []byte("  sleep                10\n"), nil, "warn", "sleep=10"},
		{"pmset failed warn", nil, errors.New("pmset: command not found"), "warn", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runner := &fakeDoctorRunner{out: tc.out, err: tc.err}
			deps := newDoctorDeps()
			deps.run = runner
			ck := checkNodeSleep(deps)
			if ck.Status != tc.status {
				t.Fatalf("check=%+v, want %s", ck, tc.status)
			}
			if tc.wantIn != "" && !strings.Contains(ck.Detail, tc.wantIn) {
				t.Fatalf("detail=%q, want contains %q", ck.Detail, tc.wantIn)
			}
			if tc.err == nil && !equalStrings(runner.calls[0], []string{"pmset", "-g"}) {
				t.Fatalf("argv=%v, want pmset -g", runner.calls[0])
			}
		})
	}
}

func TestDoctorReportJSONShapeAndNoSecrets(t *testing.T) {
	_, configDir, _ := doctorTestEnv(t)
	cfg := writeDoctorControlFixture(t, configDir)
	deps := newDoctorDeps()
	deps.goos = "linux"
	deps.run = &fakeDoctorRunner{err: errors.New("inactive")}
	deps.gatewayStatus = func(string, string, string) (json.RawMessage, error) {
		return doctorFakeStatusBody("mac1", "online", proto.ProtocolVersion, 1), nil
	}
	rep, err := runDoctorReport(deps, doctorOptions{})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"roles":["controller"]`) {
		t.Fatalf("roles missing: %s", raw)
	}
	if !strings.Contains(string(raw), `"failed_count":0`) {
		t.Fatalf("failed_count missing: %s", raw)
	}
	// 秘密与 pin 原文不出现在 JSON 与文本两种渲染里。
	for _, secret := range []string{"aru-agent-secret-token", cfg.GatewayPin, "sha256:abab"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("report leaks %q: %s", secret, raw)
		}
		if strings.Contains(renderDoctorText(rep), secret) {
			t.Fatalf("text leaks %q", secret)
		}
	}
}

func TestDoctorTextRenderLineShape(t *testing.T) {
	rep := &doctorReport{Checks: []doctorCheck{
		{Status: "ok", Name: "gateway-service", Detail: "已加载"},
		{Status: "warn", Name: "listen-addrs", Detail: "地址漂移", Next: "aru up --install"},
	}}
	out := renderDoctorText(rep)
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("lines=%q", lines)
	}
	if lines[0] != "ok gateway-service: 已加载" {
		t.Fatalf("line0=%q", lines[0])
	}
	if !strings.HasPrefix(lines[1], "warn listen-addrs: 地址漂移（下一步：aru up --install）") {
		t.Fatalf("line1=%q", lines[1])
	}
}

// doctorRealListWindowsFixture 把 adapter/desktop 的真实上游录制
// （list_windows.json，2 个窗口）包成 call 响应形状，doctor 的计数判据对着
// 真实形状锁。
func doctorRealListWindowsFixture(t *testing.T) json.RawMessage {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "adapter", "desktop", "testdata", "list_windows.json"))
	if err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(struct {
		Status string          `json:"status"`
		Result json.RawMessage `json:"result"`
	}{Status: proto.CallSucceeded, Result: raw})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestDoctorWindowCountUsesUpstreamShape(t *testing.T) {
	count, err := doctorWindowCount(doctorRealListWindowsFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("count=%d, want 2 (real upstream recording)", count)
	}
	if _, err := doctorWindowCount(json.RawMessage(`{"status":"FAILED","error":"PERMISSION_MISSING"}`)); err == nil ||
		!strings.Contains(err.Error(), "PERMISSION_MISSING") {
		t.Fatalf("err=%v, want upstream error surfaced", err)
	}
}

func TestDoctorTestReleasesLeaseOnEveryFailurePath(t *testing.T) {
	doctorTestEnv(t)
	configDir := t.TempDir()
	cfg := writeDoctorControlFixture(t, configDir)
	controlPath := filepath.Join(configDir, "aru", "config.json")
	gw, pin, device := cfg.Gateway, cfg.GatewayPin, "mac1"

	t.Run("acquire busy: no release", func(t *testing.T) {
		calls := 0
		deps := newDoctorDeps()
		deps.hooks.acquire = func(g, p, tok, d string) (string, error) {
			calls++
			return "", &proto.Error{Code: proto.BUSY, Message: "held"}
		}
		deps.hooks.release = func(string, string, string, string) error {
			t.Fatal("release must not run when acquire failed")
			return nil
		}
		res := runDoctorTest(deps, &cfg, controlPath, device)
		if calls != 1 || res.OK || res.Stage != "acquire" || res.LeaseID != "" {
			t.Fatalf("res=%+v calls=%d", res, calls)
		}
		if !strings.Contains(res.Detail, "租约忙") || res.Next == "" {
			t.Fatalf("detail=%q next=%q", res.Detail, res.Next)
		}
	})

	t.Run("call permission missing: released", func(t *testing.T) {
		var released []string
		deps := newDoctorDeps()
		deps.hooks.acquire = func(g, p, tok, d string) (string, error) { return "l_1", nil }
		deps.hooks.callWindows = func(g, p, tok, id string) (json.RawMessage, error) {
			return nil, &proto.Error{Code: proto.PERMISSION_MISSING, Message: "tcc"}
		}
		deps.hooks.release = func(g, p, tok, id string) error {
			released = append(released, id)
			return nil
		}
		res := runDoctorTest(deps, &cfg, controlPath, device)
		if res.OK || res.Stage != "call" || res.LeaseID != "l_1" {
			t.Fatalf("res=%+v", res)
		}
		if len(released) != 1 || released[0] != "l_1" {
			t.Fatalf("released=%v, want exactly one release of l_1", released)
		}
		if !strings.Contains(res.Detail, "权限缺失") || !strings.Contains(res.Detail, "租约已归还") {
			t.Fatalf("detail=%q", res.Detail)
		}
		if !strings.Contains(res.Next, "aru node request-permissions") {
			t.Fatalf("next=%q", res.Next)
		}
	})

	t.Run("malformed call result: released", func(t *testing.T) {
		released := 0
		deps := newDoctorDeps()
		deps.hooks.acquire = func(g, p, tok, d string) (string, error) { return "l_2", nil }
		deps.hooks.callWindows = func(g, p, tok, id string) (json.RawMessage, error) {
			return json.RawMessage(`{"status":"SUCCEEDED"}`), nil
		}
		deps.hooks.release = func(g, p, tok, id string) error { released++; return nil }
		res := runDoctorTest(deps, &cfg, controlPath, device)
		if res.OK || res.Stage != "call" || released != 1 {
			t.Fatalf("res=%+v released=%d", res, released)
		}
	})

	t.Run("release itself fails: reported", func(t *testing.T) {
		deps := newDoctorDeps()
		deps.hooks.acquire = func(g, p, tok, d string) (string, error) { return "l_3", nil }
		deps.hooks.callWindows = func(g, p, tok, id string) (json.RawMessage, error) {
			return doctorRealListWindowsFixture(t), nil
		}
		deps.hooks.release = func(g, p, tok, id string) error {
			return &proto.Error{Code: proto.INTERNAL, Message: "gateway gone"}
		}
		res := runDoctorTest(deps, &cfg, controlPath, device)
		if res.OK || res.Stage != "release" || !strings.Contains(res.Next, "aru lease release --lease l_3") {
			t.Fatalf("res=%+v", res)
		}
	})

	t.Run("happy path counts windows", func(t *testing.T) {
		deps := newDoctorDeps()
		deps.hooks.acquire = func(g, p, tok, d string) (string, error) {
			if g != gw || p != pin || tok != "aru-agent-secret-token" || d != device {
				t.Fatalf("acquire args gateway=%s pin=%s token=%q device=%s", g, p, tok, d)
			}
			return "l_4", nil
		}
		deps.hooks.callWindows = func(g, p, tok, id string) (json.RawMessage, error) {
			return doctorRealListWindowsFixture(t), nil
		}
		deps.hooks.release = func(g, p, tok, id string) error { return nil }
		res := runDoctorTest(deps, &cfg, controlPath, device)
		if !res.OK || res.Stage != "done" || res.Windows == nil || *res.Windows != 2 {
			t.Fatalf("res=%+v", res)
		}
	})
}

func TestDoctorTestRequiresControllerConfig(t *testing.T) {
	_, _, dataDir := doctorTestEnv(t)
	writeDoctorNodeFixture(t, dataDir)
	deps := newDoctorDeps()
	deps.goos = "linux"
	deps.run = &fakeDoctorRunner{err: errors.New("inactive")}
	deps.gatewayReach = func(string, string) error { return nil }
	_, err := runDoctorReport(deps, doctorOptions{test: true, device: "mac1"})
	if !errors.Is(err, errNoTestDevice) {
		t.Fatalf("err=%v, want errNoTestDevice", err)
	}
}

func TestDoctorBothRolesRunBothGroups(t *testing.T) {
	_, configDir, dataDir := doctorTestEnv(t)
	writeDoctorControlFixture(t, configDir)
	writeDoctorNodeFixture(t, dataDir)
	writeDoctorPermissionsFixture(t, dataDir, node.PermissionStateFile{
		Items:     map[string]string{"accessibility": "granted", "screen_recording": "granted"},
		CheckedAt: time.Now(), Ready: true,
	})
	runner := &fakeDoctorRunner{}
	deps := newDoctorDeps()
	deps.goos = "darwin"
	deps.run = runner
	deps.uid = func() (string, error) { return "501", nil }
	deps.candidateIPv4s = func() ([]netip.Addr, error) { return nil, nil }
	deps.gatewayStatus = func(string, string, string) (json.RawMessage, error) {
		return doctorFakeStatusBody("mac1", "online", proto.ProtocolVersion, 1), nil
	}
	deps.gatewayReach = func(string, string) error { return nil }
	rep, err := runDoctorReport(deps, doctorOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Roles) != 2 {
		t.Fatalf("roles=%v, want controller+node", rep.Roles)
	}
	names := make([]string, 0, len(rep.Checks))
	for _, c := range rep.Checks {
		names = append(names, c.Name)
	}
	want := []string{"gateway-service", "listen-addrs", "gateway-status", "node-service", "node-gateway", "node-permissions", "node-sleep"}
	if !equalStrings(names, want) {
		t.Fatalf("checks=%v, want %v", names, want)
	}
}
