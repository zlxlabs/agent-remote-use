package agentdevice

// ios-device（USB iPad/iPhone 真机）适配器测试：全部行为断言以
// testdata/0.21.37-ios-device 真实录制为 fixture——
//   - 成功路径经子进程假 CLI 回放（argv 逐元素比对，未录制形状即红）；
//   - 失败映射经 in-process execer 注入录制原样字节（含 03a 端到端假 CLI
//     回放），断言锁定决策 5 的 PERMISSION_MISSING 与现有规则映射；
//   - env 注入与录制 env.json 逐字对账（占位符解析后）。
//
// press/fill/get 的 ref 经 pinRef 加 ~s<代数> 后缀后下发，录制 argv 是裸
// @eN：回放用 Step.Map 把本侧带代数的 ref 反向替换成录制形状；期望 stdout
// 两侧共用同一份 Replay，替换自洽。

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/adapter/agentdevice/agentdevicefake"
	"github.com/zlxlabs/agent-remote-use/adapter/agentdevice/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

const iosDeviceTestdata = "testdata/0.21.37-ios-device"

// iosTeamID/iosBundleID 取自录制 env.json 的注入值（00b-help 与各录制一致）。
const (
	iosTeamID       = "YLZ2C6U7CH"
	iosRunnerBundle = "com.zlxlabs.aru.agentdevice.runner"
	// iosProbeStateToken 是录制 argv/env 里的探针 state 目录占位路径。
	iosProbeStateToken = "<HOME>/.aru-agentdevice-ios-device-probe/state"
	iosProbeClaimsDir  = "<HOME>/.aru-agentdevice-ios-device-probe/claims"
)

// startIOSDevice 装好子进程假 CLI（录制根指向 0.21.37-ios-device）并返回
// 绑定 ios-device 资源的适配器；签名变量按录制 env 注入值配置。
func startIOSDevice(t *testing.T, steps []fakeStep) *Adapter {
	t.Helper()
	dir := t.TempDir()
	lk := agentdevicefake.Start(t, agentdevicefake.Opts{
		Dir:        dir,
		Recordings: iosDeviceTestdata,
		Udid:       fakeUdid,
		StateDir:   filepath.Join(dir, "state"),
		Steps:      steps,
	})
	host, err := New(Config{
		Bin: lk.Bin, StateDir: lk.StateDir, ClaimsDir: lk.ClaimsDir,
		Targets: []Target{{
			Resource: decl.ResourceIOSDevice, Platform: platformIOS,
			Udid: fakeUdid, AllowedApps: []string{"com.apple.Preferences"},
			IosTeamID: iosTeamID, IosBundleID: iosRunnerBundle,
		}},
	}, lk.Dir)
	if err != nil {
		t.Fatal(err)
	}
	return host.Bind(decl.ResourceIOSDevice)
}

// newIOSDeviceStub 造一个 ios-device 资源的 execer 注入适配器（不落子进程）。
// allowed_apps 放开为 "*"：失败映射测试专注映射本身，guard 语义由
// TestIOSDeviceOpenWhitelist 锁定（60 录制的 bundle 不在默认白名单内）。
func newIOSDeviceStub(execer func(string, []string, []string) ([]byte, error)) *Adapter {
	a := newStub(execer)
	a.resource = decl.ResourceIOSDevice
	a.cfg.Targets = []Target{{
		Resource: decl.ResourceIOSDevice, Platform: platformIOS,
		Udid: fakeUdid, AllowedApps: []string{"*"},
		IosTeamID: iosTeamID, IosBundleID: iosRunnerBundle,
	}}
	return a
}

// --- 锁定决策 1/2：config 校验 ----------------------------------------------

func TestLoadConfigIOSDevice(t *testing.T) {
	dir := t.TempDir()
	write := func(t *testing.T, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, ConfigFile), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	okBody := `{"bin":"/opt/agent-device","state_dir":"/var/state","claims_dir":"/var/claims","targets":[{"resource":"ios-device","platform":"ios","udid":"UDID1","allowed_apps":["com.apple.Preferences"],"ios_team_id":"` + iosTeamID + `","ios_bundle_id":"` + iosRunnerBundle + `"}]}`

	t.Run("ok with team and bundle id", func(t *testing.T) {
		write(t, okBody)
		cfg, err := LoadConfig(dir)
		if err != nil {
			t.Fatal(err)
		}
		got := cfg.Targets[0]
		if got.Resource != decl.ResourceIOSDevice || got.Udid != "UDID1" ||
			got.AllowedApps[0] != "com.apple.Preferences" ||
			got.IosTeamID != iosTeamID || got.IosBundleID != iosRunnerBundle {
			t.Fatalf("targets=%+v", cfg.Targets)
		}
	})
	t.Run("ok without optional bundle id", func(t *testing.T) {
		write(t, `{"bin":"/opt/agent-device","state_dir":"/var/state","claims_dir":"/var/claims","targets":[{"resource":"ios-device","platform":"ios","udid":"UDID1","allowed_apps":["com.apple.Preferences"],"ios_team_id":"`+iosTeamID+`"}]}`)
		cfg, err := LoadConfig(dir)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Targets[0].IosBundleID != "" {
			t.Fatalf("bundle id=%q want empty", cfg.Targets[0].IosBundleID)
		}
	})
	t.Run("missing allowed_apps rejected", func(t *testing.T) {
		write(t, `{"bin":"/opt/agent-device","state_dir":"/var/state","claims_dir":"/var/claims","targets":[{"resource":"ios-device","platform":"ios","udid":"UDID1","ios_team_id":"`+iosTeamID+`"}]}`)
		if err := mustBadRequest(t, dir); !strings.Contains(err.Error(), "allowed_apps") {
			t.Fatalf("err=%v want allowed_apps", err)
		}
	})
	t.Run("empty allowed_apps rejected", func(t *testing.T) {
		write(t, `{"bin":"/opt/agent-device","state_dir":"/var/state","claims_dir":"/var/claims","targets":[{"resource":"ios-device","platform":"ios","udid":"UDID1","allowed_apps":[],"ios_team_id":"`+iosTeamID+`"}]}`)
		if err := mustBadRequest(t, dir); !strings.Contains(err.Error(), "allowed_apps") {
			t.Fatalf("err=%v want allowed_apps", err)
		}
	})
	t.Run("missing ios_team_id rejected", func(t *testing.T) {
		write(t, `{"bin":"/opt/agent-device","state_dir":"/var/state","claims_dir":"/var/claims","targets":[{"resource":"ios-device","platform":"ios","udid":"UDID1","allowed_apps":["com.apple.Preferences"]}]}`)
		if err := mustBadRequest(t, dir); !strings.Contains(err.Error(), "ios_team_id") {
			t.Fatalf("err=%v want ios_team_id", err)
		}
	})
	t.Run("lowercase team id rejected", func(t *testing.T) {
		write(t, `{"bin":"/opt/agent-device","state_dir":"/var/state","claims_dir":"/var/claims","targets":[{"resource":"ios-device","platform":"ios","udid":"UDID1","allowed_apps":["com.apple.Preferences"],"ios_team_id":"ylz2c6u7ch"}]}`)
		if err := mustBadRequest(t, dir); !strings.Contains(err.Error(), "ios_team_id") {
			t.Fatalf("err=%v want ios_team_id", err)
		}
	})
	t.Run("short team id rejected", func(t *testing.T) {
		write(t, `{"bin":"/opt/agent-device","state_dir":"/var/state","claims_dir":"/var/claims","targets":[{"resource":"ios-device","platform":"ios","udid":"UDID1","allowed_apps":["com.apple.Preferences"],"ios_team_id":"ABC123"}]}`)
		if err := mustBadRequest(t, dir); !strings.Contains(err.Error(), "ios_team_id") {
			t.Fatalf("err=%v want ios_team_id", err)
		}
	})
	t.Run("bad bundle id rejected", func(t *testing.T) {
		write(t, `{"bin":"/opt/agent-device","state_dir":"/var/state","claims_dir":"/var/claims","targets":[{"resource":"ios-device","platform":"ios","udid":"UDID1","allowed_apps":["com.apple.Preferences"],"ios_team_id":"`+iosTeamID+`","ios_bundle_id":"not-a-bundle"}]}`)
		if err := mustBadRequest(t, dir); !strings.Contains(err.Error(), "ios_bundle_id") {
			t.Fatalf("err=%v want ios_bundle_id", err)
		}
	})
	t.Run("star-only allowed_apps ok", func(t *testing.T) {
		write(t, `{"bin":"/opt/agent-device","state_dir":"/var/state","claims_dir":"/var/claims","targets":[{"resource":"ios-device","platform":"ios","udid":"UDID1","allowed_apps":["*"],"ios_team_id":"`+iosTeamID+`"}]}`)
		if _, err := LoadConfig(dir); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("mixed star rejected", func(t *testing.T) {
		write(t, `{"bin":"/opt/agent-device","state_dir":"/var/state","claims_dir":"/var/claims","targets":[{"resource":"ios-device","platform":"ios","udid":"UDID1","allowed_apps":["*","com.apple.Preferences"],"ios_team_id":"`+iosTeamID+`"}]}`)
		if err := mustBadRequest(t, dir); !strings.Contains(err.Error(), "only entry") {
			t.Fatalf("err=%v want only entry", err)
		}
	})
	t.Run("bad package entry rejected", func(t *testing.T) {
		write(t, `{"bin":"/opt/agent-device","state_dir":"/var/state","claims_dir":"/var/claims","targets":[{"resource":"ios-device","platform":"ios","udid":"UDID1","allowed_apps":["Preferences"],"ios_team_id":"`+iosTeamID+`"}]}`)
		if err := mustBadRequest(t, dir); !strings.Contains(err.Error(), "reverse-DNS") {
			t.Fatalf("err=%v want reverse-DNS", err)
		}
	})
	t.Run("ios-sim with ios_team_id rejected", func(t *testing.T) {
		write(t, `{"bin":"/opt/agent-device","state_dir":"/var/state","claims_dir":"/var/claims","targets":[{"resource":"ios-sim","platform":"ios","udid":"UDID1","ios_team_id":"`+iosTeamID+`"}]}`)
		if err := mustBadRequest(t, dir); !strings.Contains(err.Error(), "ios_team_id") {
			t.Fatalf("err=%v want ios_team_id", err)
		}
	})
	t.Run("ios-sim with ios_bundle_id rejected", func(t *testing.T) {
		write(t, `{"bin":"/opt/agent-device","state_dir":"/var/state","claims_dir":"/var/claims","targets":[{"resource":"ios-sim","platform":"ios","udid":"UDID1","ios_bundle_id":"`+iosRunnerBundle+`"}]}`)
		if err := mustBadRequest(t, dir); !strings.Contains(err.Error(), "ios_bundle_id") {
			t.Fatalf("err=%v want ios_bundle_id", err)
		}
	})
	t.Run("android target with ios_team_id rejected", func(t *testing.T) {
		write(t, `{"bin":"/opt/agent-device","state_dir":"/var/state","claims_dir":"/var/claims","targets":[{"resource":"android-emu","platform":"android","serial":"EMU1","ios_team_id":"`+iosTeamID+`"}]}`)
		if err := mustBadRequest(t, dir); !strings.Contains(err.Error(), "ios_team_id") {
			t.Fatalf("err=%v want ios_team_id", err)
		}
	})
	t.Run("platform android on ios-device rejected", func(t *testing.T) {
		write(t, `{"bin":"/opt/agent-device","state_dir":"/var/state","claims_dir":"/var/claims","targets":[{"resource":"ios-device","platform":"android","serial":"S"}]}`)
		if err := mustBadRequest(t, dir); !strings.Contains(err.Error(), "ios") {
			t.Fatalf("err=%v want ios platform pairing", err)
		}
	})
}

// --- 锁定决策 3：env 注入与录制 env.json 逐字一致 ---------------------------

// TestIOSDeviceEnvMatchesRecording：ios-device 调用的子进程 env 必须与录制
// env.json 一致（HOME/state/claims 等宿主占位符解析成本节点值；HOME/PATH/
// TMPDIR 为继承项只断言存在非空）。改坏 childEnv 的 ios 注入会让本测试红。
func TestIOSDeviceEnvMatchesRecording(t *testing.T) {
	a := startIOSDevice(t, []fakeStep{{Dir: "12-wait-1500", Map: map[string]string{"aru-probe-1": leaseSess}}})
	if _, err := a.Invoke("wait", bindParams(t, a, map[string]any{"ms": 1500})); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	caps := readCapture(t, a)
	if len(caps) != 1 {
		t.Fatalf("invocations=%d want 1", len(caps))
	}
	var recorded map[string]string
	if err := json.Unmarshal(agentdevicefake.Recording(t, iosDeviceTestdata, "03-snapshot-i-settings", "env.json"), &recorded); err != nil {
		t.Fatal(err)
	}
	// 假 CLI 只捕aso AGENT_DEVICE_*/CI 键（HOME/PATH/TMPDIR 是宿主继承项，
	// 节点不控制，不在比对范围）；受控键与录制 env.json 逐字一致（占位符
	// 解析为本节点值）。改坏 childEnv 的固定项或 ios 注入会让本测试红。
	want := map[string]string{}
	for k, v := range recorded {
		switch v {
		case iosProbeStateToken:
			v = a.cfg.StateDir
		case iosProbeClaimsDir:
			v = a.cfg.ClaimsDir
		}
		switch k {
		case "HOME", "PATH", "TMPDIR":
			continue
		}
		want[k] = v
	}
	for k, v := range want {
		if caps[0].Env[k] != v {
			t.Fatalf("env %s=%q want %q (recording env.json verbatim)", k, caps[0].Env[k], v)
		}
	}
	if len(caps[0].Env) != len(want) {
		t.Fatalf("env keys=%v want exactly the recording-controlled set %v", caps[0].Env, want)
	}
}

// TestIOSSimEnvHasNoIOSVars：ios-sim 调用不得注入 iOS 签名变量（锁定决策 3
// 「其它资源不注入」）。改坏 childEnv 的按资源判定会让本测试红。
func TestIOSSimEnvHasNoIOSVars(t *testing.T) {
	a := startFake(t, []fakeStep{{Dir: "12-wait-1500", Map: map[string]string{"aru-probe-1": leaseSess}}})
	if _, err := a.Invoke("wait", bindParams(t, a, map[string]any{"ms": 1500})); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	env := readCapture(t, a)[0].Env
	for _, k := range []string{"AGENT_DEVICE_IOS_TEAM_ID", "AGENT_DEVICE_IOS_BUNDLE_ID"} {
		if _, ok := env[k]; ok {
			t.Fatalf("ios-sim env must not carry %s", k)
		}
	}
}

// --- 锁定决策 4：动作表与 argv 形状 ----------------------------------------

// TestIOSDeviceOpenArgv：open 带 --timeout 600000（录制 01 主成功形状）与
// --udid/--platform；不开放调用方 --timeout。改坏 appendCommandArgs 的
// ios-device 分支或 invokeDeviceArgs 会让本测试红。
func TestIOSDeviceOpenArgv(t *testing.T) {
	a := startIOSDevice(t, []fakeStep{{Dir: "01-open-settings", Map: map[string]string{"aru-probe-1": leaseSess}}})
	if _, err := a.Invoke("open", bindParams(t, a, map[string]any{"bundle_id": "com.apple.Preferences"})); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	caps := readCapture(t, a)
	if len(caps) != 1 {
		t.Fatalf("invocations=%d want 1", len(caps))
	}
	want := []string{"open", "com.apple.Preferences", "--timeout", "600000",
		"--session", leaseSess, "--udid", fakeUdid, "--platform", "ios",
		"--json", "--daemon-transport", "socket", "--state-dir", a.cfg.StateDir}
	if !slices.Equal(caps[0].Argv, want) {
		t.Fatalf("argv=%q want %q", caps[0].Argv, want)
	}
}

// TestIOSDeviceSnapshotHasNoDeviceArgs：snapshot 等非 open 命令不带设备参数
// （录制 03/05/07/17 等，daemon 按 session 路由）。改坏 invokeDeviceArgs
// 的非 open 分支（回落 --udid）会让假 CLI 在此红。
func TestIOSDeviceSnapshotHasNoDeviceArgs(t *testing.T) {
	a := startIOSDevice(t, []fakeStep{{Dir: "03-snapshot-i-settings", Map: map[string]string{"aru-probe-1": leaseSess}}})
	if _, err := a.Invoke("snapshot", bindParams(t, a, nil)); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	got := readCapture(t, a)[0].Argv
	want := []string{"snapshot", "-i", "--session", leaseSess,
		"--json", "--daemon-transport", "socket", "--state-dir", a.cfg.StateDir}
	if !slices.Equal(got, want) {
		t.Fatalf("argv=%q want %q", got, want)
	}
}

// TestIOSDeviceSuccessReplays：完成条件「成功录制回放得到成功」。带 ref 的
// 动作先回放 snapshot（03）建立调用方 frame，内部复核 snapshot 回放 03b
// （代数 551014），Map 把带代数 ref 换回录制形状。
func TestIOSDeviceSuccessReplays(t *testing.T) {
	pinned := func(ref, gen string) map[string]string {
		return map[string]string{"aru-probe-1": leaseSess, ref: ref + "~s" + gen}
	}
	cases := []struct {
		name   string
		steps  []fakeStep
		tool   string
		params map[string]any
	}{
		{"open", []fakeStep{{Dir: "01-open-settings", Map: map[string]string{"aru-probe-1": leaseSess}}},
			"open", map[string]any{"bundle_id": "com.apple.Preferences"}},
		{"snapshot", []fakeStep{{Dir: "03-snapshot-i-settings", Map: map[string]string{"aru-probe-1": leaseSess}}},
			"snapshot", nil},
		{"get", []fakeStep{
			{Dir: "03-snapshot-i-settings", Map: map[string]string{"aru-probe-1": leaseSess}},
			{Dir: "03b-snapshot-i-settings-2", Map: map[string]string{"aru-probe-1": leaseSess}},
			{Dir: "05-get-text", Map: pinned("@e12", "551014")},
		}, "get", map[string]any{"ref": "@e12"}},
		{"is selector", []fakeStep{{Dir: "06c-is-visible-selector", Map: map[string]string{"aru-probe-1": leaseSess}}},
			"is", map[string]any{"selector": `id="com.apple.settings.battery"`}},
		{"press settle", []fakeStep{
			{Dir: "03-snapshot-i-settings", Map: map[string]string{"aru-probe-1": leaseSess}},
			{Dir: "03b-snapshot-i-settings-2", Map: map[string]string{"aru-probe-1": leaseSess}},
			{Dir: "07-press-settle", Map: pinned("@e12", "551014")},
		}, "press", map[string]any{"ref": "@e12"}},
		{"fill", []fakeStep{
			{Dir: "03-snapshot-i-settings", Map: map[string]string{"aru-probe-1": leaseSess}},
			{Dir: "03b-snapshot-i-settings-2", Map: map[string]string{"aru-probe-1": leaseSess}},
			{Dir: "09-fill-search-en", Map: pinned("@e20", "551014")},
		}, "fill", map[string]any{"ref": "@e20", "text": "Aru Probe"}},
		{"scroll", []fakeStep{{Dir: "11-scroll-down", Map: map[string]string{"aru-probe-1": leaseSess}}},
			"scroll", map[string]any{"direction": "down", "amount": 0.4}},
		{"wait", []fakeStep{{Dir: "12-wait-1500", Map: map[string]string{"aru-probe-1": leaseSess}}},
			"wait", map[string]any{"ms": 1500}},
		{"home", []fakeStep{{Dir: "17-home", Map: map[string]string{"aru-probe-1": leaseSess}}},
			"home", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := startIOSDevice(t, c.steps)
			if len(c.steps) > 1 {
				// ref 类动作：先回放 step0 建立调用方 frame（pinRef 的内部复核
				// snapshot 落在 step1）。
				if _, err := a.Invoke("snapshot", bindParams(t, a, nil)); err != nil {
					t.Fatalf("caller snapshot: %v", err)
				}
			}
			out, err := a.Invoke(c.tool, bindParams(t, a, c.params))
			if err != nil {
				t.Fatalf("Invoke(%s): %v", c.tool, err)
			}
			want := agentdevicefake.Replay(agentdevicefake.Recording(t, iosDeviceTestdata, c.steps[len(c.steps)-1].Dir, "stdout"), c.steps[len(c.steps)-1], nil)
			if !bytes.Equal(out, want) {
				t.Fatalf("out bytes differ from replayed recording:\n got %s\nwant %s", out, want)
			}
		})
	}
}

// TestIOSDeviceScreenshotReplays：录制 04（真机不提交 PNG，只留 files/sha256）
// 回放：data.path 必须是节点分配的租约路径（Subst+WriteFile 把录制 token 换成
// 收到的实际路径），落盘字节与录制 files/sha256 内容一致且非空。改坏
// capturePath/verifyScreenshot 会让本测试红。
func TestIOSDeviceScreenshotReplays(t *testing.T) {
	const token = "<HOME>/.aru-agentdevice-ios-device-probe/artifacts/screenshot-settings.png"
	a := startIOSDevice(t, []fakeStep{{
		Dir: "04-screenshot-settings", Map: map[string]string{"aru-probe-1": leaseSess},
		Subst: map[string]int{token: 1}, WriteFile: map[string]string{token: "files/sha256"},
	}})
	out, err := a.Invoke("screenshot", bindParams(t, a, nil))
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	var m struct {
		Data struct {
			Path string `json:"path"`
		} `json:"data"`
	}
	if json.Unmarshal(out, &m) != nil || m.Data.Path == "" {
		t.Fatalf("result=%s has no data.path", out)
	}
	if !strings.HasPrefix(m.Data.Path, filepath.Join(a.DataDir, "leases", leaseID)) {
		t.Fatalf("data.path=%s is not the node-allocated lease path", m.Data.Path)
	}
	got, err := os.ReadFile(m.Data.Path)
	if err != nil {
		t.Fatal(err)
	}
	want := agentdevicefake.Recording(t, iosDeviceTestdata, "04-screenshot-settings", "files/sha256")
	if !bytes.Equal(got, want) || len(got) == 0 {
		t.Fatalf("screenshot bytes differ from recording: got %d bytes want %d", len(got), len(want))
	}
}

// TestIOSDeviceTypeNotAvailable：锁定决策 4——ios-device 动作表不含 type，
// 调用 type 零下发直接 BAD_REQUEST。改坏 iosDeviceActions（保留 type）或
// actionTable 分支会让本测试红。
func TestIOSDeviceTypeNotAvailable(t *testing.T) {
	calls := 0
	a := newIOSDeviceStub(func(string, []string, []string) ([]byte, error) {
		calls++
		return nil, nil
	})
	if _, err := a.Invoke("type", bindParams(t, a, map[string]any{"text": "x"})); !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("err=%v want BAD_REQUEST", err)
	}
	if calls != 0 {
		t.Fatalf("producer invoked %d times, want 0", calls)
	}
}

// TestIOSDeviceDeclMatchesWhitelist：decl 与 Go 白名单一致（11 个动作、无
// type、参数集合/类型逐项对齐）。只改一边会让本测试红。
func TestIOSDeviceDeclMatchesWhitelist(t *testing.T) {
	declNames := make([]string, 0, len(decl.DeclarationIOSDevice.Actions))
	for _, act := range decl.DeclarationIOSDevice.Actions {
		declNames = append(declNames, act.Name)
	}
	specNames := make([]string, 0, len(iosDeviceActions))
	for name := range iosDeviceActions {
		specNames = append(specNames, name)
	}
	slices.Sort(declNames)
	slices.Sort(specNames)
	if !slices.Equal(declNames, specNames) {
		t.Fatalf("decl actions=%v whitelist=%v", declNames, specNames)
	}
	if slices.Contains(declNames, "type") {
		t.Fatal("ios-device must not declare type (TEXT_INPUT_NOT_FOCUSED + runner restart, contract red line 4)")
	}
	if slices.Contains(specNames, "type") {
		t.Fatal("ios-device whitelist must not contain type")
	}
	for _, act := range decl.DeclarationIOSDevice.Actions {
		props, ok := act.InputSchema["properties"].(map[string]any)
		if !ok {
			t.Fatalf("action %s schema has no properties", act.Name)
		}
		spec := iosDeviceActions[act.Name]
		if len(props) != len(spec.params) {
			t.Fatalf("action %s: schema params %d whitelist %d", act.Name, len(props), len(spec.params))
		}
		for name, raw := range props {
			ps, ok := spec.params[name]
			if !ok {
				t.Fatalf("action %s: schema param %s not whitelisted", act.Name, name)
			}
			p, _ := raw.(map[string]any)
			if p["type"] != ps.kind {
				t.Fatalf("action %s param %s: schema type=%v whitelist kind=%s", act.Name, name, p["type"], ps.kind)
			}
		}
	}
	if decl.ForResource(decl.ResourceIOSDevice).Resource != decl.ResourceIOSDevice {
		t.Fatal("ForResource must resolve ios-device to its own declaration")
	}
}

// --- 锁定决策 4：open 受 allowed_apps 约束（复用 guardOpen 语义） ----------

func TestIOSDeviceOpenWhitelist(t *testing.T) {
	t.Run("outside whitelist is zero-call BAD_REQUEST", func(t *testing.T) {
		calls := 0
		a := newStub(func(string, []string, []string) ([]byte, error) {
			calls++
			return nil, nil
		})
		a.resource = decl.ResourceIOSDevice
		a.cfg.Targets = []Target{{
			Resource: decl.ResourceIOSDevice, Platform: platformIOS,
			Udid: fakeUdid, AllowedApps: []string{"com.apple.Preferences"},
			IosTeamID: iosTeamID, IosBundleID: iosRunnerBundle,
		}}
		_, err := a.Invoke("open", bindParams(t, a, map[string]any{"bundle_id": "com.apple.MobileAddressBook"}))
		if !proto.Is(err, proto.BAD_REQUEST) || !strings.Contains(err.Error(), "allowed_apps") {
			t.Fatalf("err=%v want BAD_REQUEST allowed_apps", err)
		}
		if calls != 0 {
			t.Fatalf("producer invoked %d times, want 0", calls)
		}
	})
	t.Run("inside whitelist reaches producer", func(t *testing.T) {
		a := startIOSDevice(t, []fakeStep{{Dir: "01-open-settings", Map: map[string]string{"aru-probe-1": leaseSess}}})
		if _, err := a.Invoke("open", bindParams(t, a, map[string]any{"bundle_id": "com.apple.Preferences"})); err != nil {
			t.Fatalf("Invoke: %v", err)
		}
		if n := len(readCapture(t, a)); n != 1 {
			t.Fatalf("invocations=%d want 1", n)
		}
	})
}

// --- 锁定决策 5：失败映射 ---------------------------------------------------

// TestIOSDeviceCertUntrustedReplayEndToEnd：03a（证书未信任，rc=1）经假 CLI
// 全链路回放 → PERMISSION_MISSING，消息含信任路径与上游 code；宿主路径/
// diagnosticId/xcodebuild.stderr 不得外泄。这就是卡面 E2E 断言。
func TestIOSDeviceCertUntrustedReplayEndToEnd(t *testing.T) {
	a := startIOSDevice(t, []fakeStep{{Dir: "03a-snapshot-untrusted-cert", Map: map[string]string{"aru-probe-1": leaseSess}}})
	_, err := a.Invoke("snapshot", bindParams(t, a, nil))
	if !proto.Is(err, proto.PERMISSION_MISSING) {
		t.Fatalf("err=%v want PERMISSION_MISSING", err)
	}
	for _, sub := range []string{"COMMAND_FAILED", "VPN 与设备管理", "信任"} {
		if !strings.Contains(err.Error(), sub) {
			t.Fatalf("err=%v want substring %q", err, sub)
		}
	}
	for _, absent := range []string{"logPath", "diagnosticId", "<HOME>", "runner.log", "derived"} {
		if strings.Contains(err.Error(), absent) {
			t.Fatalf("err=%v must not contain %q", err, absent)
		}
	}
}

// TestIOSDeviceFailureMappings：完成条件「错误录制回放得到锁定决策 5 与现有
// 规则对应的错误码与消息」。press/fill 带 ref，注入序列为 caller snapshot +
// 内部复核 snapshot + 目标失败录制。改坏 mapFailureEnvelope 的 ios 挂钩或
// 现有规则会让对应子测试红。
func TestIOSDeviceFailureMappings(t *testing.T) {
	snap := agentdevicefake.Recording(t, iosDeviceTestdata, "03-snapshot-i-settings", "stdout")
	// 14 的 @e106 属于 10a（143 节点搜索页）的 frame：03 只有 e1..e39，本地
	// pinRef 会先 STALE，到不了映射层。
	snapWide := agentdevicefake.Recording(t, iosDeviceTestdata, "10a-snapshot-i-search-en", "stdout")
	// ref 类失败的注入序列：前两次调用都是 snapshot（caller + 内部复核）。
	refSeq := func(snap []byte, failure []byte) func(string, []string, []string) ([]byte, error) {
		calls := 0
		return func(_ string, argv []string, _ []string) ([]byte, error) {
			calls++
			if argv[0] == "snapshot" {
				return snap, nil
			}
			return failure, exitErr(1)
		}
	}
	deriveDevtools := bytes.ReplaceAll(
		agentdevicefake.Recording(t, iosDeviceTestdata, "71-snapshot-wrong-team", "stdout"),
		[]byte(`"signing_provisioning_profile_missing"`),
		[]byte(`"devtools_security_developer_mode_disabled"`))
	cases := []struct {
		name       string
		tool       string
		params     map[string]any
		out        []byte
		snap       []byte
		want       string
		wantSub    []string
		wantAbsent []string
	}{
		{
			name: "71 wrong team signing profile missing", tool: "snapshot", snap: snap,
			out:        agentdevicefake.Recording(t, iosDeviceTestdata, "71-snapshot-wrong-team", "stdout"),
			want:       proto.PERMISSION_MISSING,
			wantSub:    []string{"COMMAND_FAILED", "描述文件", "登记", "Team ID", "7 天", "Xcode"},
			wantAbsent: []string{"logPath", "diagnosticId", "AAAAAAAAAA"},
		},
		{
			name: "devtools developer mode disabled (derived from 71 shape)", tool: "snapshot",
			out:     deriveDevtools,
			want:    proto.PERMISSION_MISSING,
			wantSub: []string{"DevToolsSecurity -enable"},
		},
		{
			name: "06b ambiguous match", tool: "is", params: map[string]any{"selector": `label="通用"`},
			out:  agentdevicefake.Recording(t, iosDeviceTestdata, "06b-is-visible-ambiguous", "stdout"),
			want: proto.TOOL_UNAVAILABLE, wantSub: []string{"AMBIGUOUS_MATCH"},
		},
		{
			name: "07a press needs complete frame", tool: "press", params: map[string]any{"ref": "@e12"}, snap: snap,
			out:  agentdevicefake.Recording(t, iosDeviceTestdata, "07a-press-needs-complete-frame", "stdout"),
			want: proto.TOOL_UNAVAILABLE, wantSub: []string{"COMMAND_FAILED"},
		},
		{
			name: "09b chinese fill mismatch", tool: "fill", params: map[string]any{"ref": "@e20", "text": "测试"}, snap: snap,
			out:  agentdevicefake.Recording(t, iosDeviceTestdata, "09b-fill-search-zh", "stdout"),
			want: proto.TOOL_UNAVAILABLE, wantSub: []string{"TEXT_ENTRY_MISMATCH"},
		},
		{
			name: "14 press old ref", tool: "press", params: map[string]any{"ref": "@e106"}, snap: snapWide,
			out:  agentdevicefake.Recording(t, iosDeviceTestdata, "14-press-old-ref", "stdout"),
			want: proto.TOOL_UNAVAILABLE, wantSub: []string{"COMMAND_FAILED"},
		},
		{
			name: "30 back swipe no change is dispatched unknown", tool: "back", snap: snap,
			out:  agentdevicefake.Recording(t, iosDeviceTestdata, "30-back-in-app", "stdout"),
			want: proto.RESULT_UNKNOWN, wantSub: []string{"outcome unknown"},
		},
		{
			name: "34 device in use", tool: "open", params: map[string]any{"bundle_id": "com.apple.Preferences"}, snap: snap,
			out:  agentdevicefake.Recording(t, iosDeviceTestdata, "34-open-s2-conflict", "stdout"),
			want: proto.TOOL_UNAVAILABLE, wantSub: []string{"DEVICE_IN_USE"},
		},
		{
			name: "60 open not installed is dispatched unknown", tool: "open", params: map[string]any{"bundle_id": "com.example.nonexistent"}, snap: snap,
			out:  agentdevicefake.Recording(t, iosDeviceTestdata, "60-open-not-installed", "stdout"),
			want: proto.RESULT_UNKNOWN, wantSub: []string{"outcome unknown"},
			wantAbsent: []string{"logPath", "diagnosticId"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var execer func(string, []string, []string) ([]byte, error)
			if c.tool == "press" || c.tool == "fill" {
				execer = refSeq(c.snap, c.out)
			} else {
				execer = func(string, []string, []string) ([]byte, error) { return c.out, exitErr(1) }
			}
			a := newIOSDeviceStub(execer)
			if c.tool == "press" || c.tool == "fill" {
				// ref 类动作先经一次成功的 caller snapshot 建立 frame（内部复核
				// snapshot 由 pinRef 自动发，refSeq 两处都回放 03）。
				if _, err := a.Invoke("snapshot", bindParams(t, a, nil)); err != nil {
					t.Fatalf("caller snapshot: %v", err)
				}
			}
			_, err := a.Invoke(c.tool, bindParams(t, a, c.params))
			if !proto.Is(err, c.want) {
				t.Fatalf("err=%v want %s", err, c.want)
			}
			for _, sub := range c.wantSub {
				if !strings.Contains(err.Error(), sub) {
					t.Fatalf("err=%v want substring %q", err, sub)
				}
			}
			for _, sub := range c.wantAbsent {
				if strings.Contains(err.Error(), sub) {
					t.Fatalf("err=%v must not contain %q", err, sub)
				}
			}
		})
	}
}

// --- 回收：close 不带设备参数、device status 带 --udid/--platform（32/35/37） -

// TestIOSDeviceCleanupSessionArgv：回收序列 close（无设备参数，录制 35）→
// device status 两视图（--udid --platform ios，录制 32/37 形状；ios-device 无
// --stale 录制，两视图用 37 的干净形状经 execer 注入，argv 断言是本测试主体），
// 且整个序列的 env 注入签名变量。改坏 CleanupSession/statusDeviceArgs/deviceArgs
// 的 ios-device 分支会让 argv 断言红。
func TestIOSDeviceCleanupSessionArgv(t *testing.T) {
	closeOut := agentdevicefake.Recording(t, iosDeviceTestdata, "35-close-success", "stdout")
	statusOut := agentdevicefake.Recording(t, iosDeviceTestdata, "37-device-status-post-close", "stdout")
	var argvs [][]string
	var envs []map[string]string
	a := newIOSDeviceStub(func(_ string, argv []string, env []string) ([]byte, error) {
		argvs = append(argvs, append([]string(nil), argv...))
		m := map[string]string{}
		for _, kv := range env {
			if k, v, ok := strings.Cut(kv, "="); ok {
				m[k] = v
			}
		}
		envs = append(envs, m)
		switch {
		case argv[0] == "close":
			return closeOut, nil
		default:
			return statusOut, nil
		}
	})
	if err := a.CleanupSession(leaseID, decl.ResourceIOSDevice); err != nil {
		t.Fatalf("CleanupSession: %v", err)
	}
	if len(argvs) != 3 {
		t.Fatalf("calls=%d want 3 (close, status, status --stale)", len(argvs))
	}
	wantClose := []string{"close", "--session", leaseSess,
		"--json", "--daemon-transport", "socket", "--state-dir", a.cfg.StateDir}
	wantStatus := []string{"device", "status", "--udid", fakeUdid, "--platform", "ios", "--json"}
	wantStale := []string{"device", "status", "--stale", "--udid", fakeUdid, "--platform", "ios", "--json"}
	for i, want := range [][]string{wantClose, wantStatus, wantStale} {
		if !slices.Equal(argvs[i], want) {
			t.Fatalf("call %d argv=%q want %q", i, argvs[i], want)
		}
		if envs[i]["AGENT_DEVICE_IOS_TEAM_ID"] != iosTeamID || envs[i]["AGENT_DEVICE_IOS_BUNDLE_ID"] != iosRunnerBundle {
			t.Fatalf("call %d env missing ios signing vars: %v", i, envs[i])
		}
	}
}
