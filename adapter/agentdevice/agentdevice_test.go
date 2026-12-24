package agentdevice

// 假上游与测试基础设施：回放引擎抽在 agentdevicefake 包（消费者为
// adapter/agentdevice、node、cmd/aru 三处测试），本文件只留薄封装。
// TestMain 命中标记环境变量后跑假 CLI。子进程假 CLI 按场景文件逐步回放
// testdata/0.21.37/ 的原样字节；收到的 argv 归一化（配置值→录制占位符）后
// 与 argv.json 逐元素比对，遇到未录制的 argv 形状直接失败并把详情写进
// mismatch.log（Start 的 t.Cleanup 自检会在测试结束时带出）。
//
// in-process execer 注入用于 envelope 解析与回收视图故障测试；注入字节
// 全部来自真实录制，「故障」是录制的最小编辑派生（agentdevicefake.ApplyFault），
// 因为 0.21.37 的 device status 只录到过成功形状，失败/损坏形状在 testdata
// 里不存在。
//
// 时序：工具动作至多一次；健康探活冷却由测试直接推进截止时间，不真睡。

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/adapter/agentdevice/agentdevicefake"
	"github.com/zlxlabs/agent-remote-use/adapter/agentdevice/decl"
	"github.com/zlxlabs/agent-remote-use/internal/testfake"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestMain(m *testing.M) {
	testfake.ExecHelper()
	os.Exit(m.Run())
}

const (
	testdataDir = "testdata/0.21.37"
	leaseID     = "l1"
	leaseSess   = "aru-" + leaseID
	fakeUdid    = "UDIDTEST0001"
)

// fakeStep 即假上游场景步骤（类型别名让既有用例写法不动）。
type fakeStep = agentdevicefake.Step

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func recordingBytes(t *testing.T, parts ...string) []byte {
	t.Helper()
	return agentdevicefake.Recording(t, testdataDir, parts...)
}

func testConfig(bin, udid, stateDir, claimsDir string) Config {
	return Config{
		Bin: bin, StateDir: stateDir, ClaimsDir: claimsDir,
		Targets: []Target{{Resource: decl.ResourceIOSSim, Platform: platformIOS, Udid: udid}},
	}
}

func newStub(execer func(string, []string, []string) ([]byte, error)) *Adapter {
	return &Adapter{
		cfg:      testConfig("unused", fakeUdid, "/s", "/c"),
		resource: decl.ResourceIOSSim,
		execer:   execer,
		life:     &adapterLife{frames: map[string]*callerFrame{}},
	}
}

// exitErr 造一个携带指定退出码的真实 *exec.ExitError，供注入 execer 用。
func exitErr(code int) error { return agentdevicefake.ExitErr(code) }

// startFake 装好子进程假 CLI（helper 进程模式：包装脚本 + 场景文件 + 步进
// 计数 + 捕获文件）并返回接好配置的适配器。
func startFake(t *testing.T, steps []fakeStep) *Adapter {
	t.Helper()
	dir := t.TempDir()
	lk := agentdevicefake.Start(t, agentdevicefake.Opts{
		Dir:        dir,
		Recordings: testdataDir,
		Udid:       fakeUdid,
		StateDir:   filepath.Join(dir, "state"),
		Steps:      steps,
	})
	a, err := New(testConfig(lk.Bin, lk.Udid, lk.StateDir, lk.ClaimsDir), lk.Dir)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func readCapture(t *testing.T, adapter *Adapter) []agentdevicefake.Capture {
	t.Helper()
	return agentdevicefake.ReadCaptures(t, agentdevicefake.Layout{
		CapturePath: filepath.Join(adapter.DataDir, "capture.jsonl"),
	})
}

func bindParams(t *testing.T, a *Adapter, params map[string]any) []byte {
	t.Helper()
	b, err := BindSession(mustJSON(t, params), leaseID)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// --- 完成条件 9：Start 版本闸 ---------------------------------------------

// TestStartVersionPin：--version 输出非 PinnedVersion → TOOL_UNAVAILABLE。
// 改坏 Start 的版本比对（如换成 Contains）会让 mismatch 子测试变红；改坏
// argv 组装（多带 flag）会让 match 子测试在假 CLI 的形状校验处红（退出 92）。
func TestStartVersionPin(t *testing.T) {
	t.Run("match passes", func(t *testing.T) {
		a := startFake(t, []fakeStep{{Dir: "00-version"}})
		if err := a.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		caps := readCapture(t, a)
		if len(caps) != 1 || !slices.Equal(caps[0].Argv, []string{"--version"}) {
			t.Fatalf("capture=%v want single [--version]", caps)
		}
	})
	t.Run("mismatch is TOOL_UNAVAILABLE", func(t *testing.T) {
		a := startFake(t, []fakeStep{{Dir: "00-version", Fault: "wrong-version"}})
		err := a.Start()
		if !proto.Is(err, proto.TOOL_UNAVAILABLE) {
			t.Fatalf("err=%v want TOOL_UNAVAILABLE", err)
		}
		if !strings.Contains(err.Error(), PinnedVersion) {
			t.Fatalf("err=%v want pinned version in message", err)
		}
	})
	t.Run("missing binary is TOOL_UNAVAILABLE", func(t *testing.T) {
		_, err := New(testConfig(filepath.Join(t.TempDir(), "absent"), "u", "/s", "/c"), "")
		if !proto.Is(err, proto.TOOL_UNAVAILABLE) {
			t.Fatalf("err=%v want TOOL_UNAVAILABLE", err)
		}
	})
	t.Run("two targets share one version gate", func(t *testing.T) {
		dir := t.TempDir()
		lk := agentdevicefake.Start(t, agentdevicefake.Opts{
			Dir:        dir,
			Recordings: testdataDir,
			Udid:       fakeUdid,
			StateDir:   filepath.Join(dir, "state"),
			Steps:      []fakeStep{{Dir: "00-version"}},
		})
		host, err := New(Config{
			Bin: lk.Bin, StateDir: lk.StateDir, ClaimsDir: lk.ClaimsDir,
			Targets: []Target{
				{Resource: decl.ResourceIOSSim, Platform: platformIOS, Udid: fakeUdid},
				{Resource: "ios-sim-b", Platform: platformIOS, Udid: "UDID-B"},
			},
		}, lk.Dir)
		if err != nil {
			t.Fatal(err)
		}
		a := host.Bind(decl.ResourceIOSSim)
		b := host.Bind("ios-sim-b")
		if err := a.Start(); err != nil {
			t.Fatalf("Start a: %v", err)
		}
		if err := b.Start(); err != nil {
			t.Fatalf("Start b: %v", err)
		}
		caps := readCapture(t, a)
		if len(caps) != 1 || !slices.Equal(caps[0].Argv, []string{"--version"}) {
			t.Fatalf("capture=%v want single [--version] for both targets", caps)
		}
	})
}

func TestHealthRecoversSharedVersionGateAfterCooldown(t *testing.T) {
	a := startFake(t, []fakeStep{{Dir: "00-version", Fault: "wrong-version"}, {Dir: "00-version"}})
	b := a.Bind("ios-sim-b")
	first := a.Start()
	if !proto.Is(first, proto.TOOL_UNAVAILABLE) {
		t.Fatalf("Start=%v, want TOOL_UNAVAILABLE", first)
	}
	if err := b.Start(); err != first {
		t.Fatalf("sibling Start=%v, want cached failure %v", err, first)
	}
	if err := a.Health(); err != first {
		t.Fatalf("Health during cooldown=%v, want cached failure %v", err, first)
	}
	if caps := readCapture(t, a); len(caps) != 1 {
		t.Fatalf("startup and sibling health during cooldown invoked CLI: %+v", caps)
	}

	a.life.retryAt = time.Now().Add(-time.Second)
	if err := b.Health(); err != nil {
		t.Fatalf("sibling probe after cooldown: %v", err)
	}
	if err := a.Health(); err != nil {
		t.Fatalf("original target did not see shared recovery: %v", err)
	}
	if err := b.Start(); err != nil {
		t.Fatalf("Start after recovery: %v", err)
	}
	caps := readCapture(t, a)
	if len(caps) != 2 || !slices.Equal(caps[0].Argv, []string{"--version"}) || !slices.Equal(caps[1].Argv, []string{"--version"}) {
		t.Fatalf("capture=%+v; want only failed and successful --version probes", caps)
	}
}

// --- 完成条件 5 / 不变式 4：节点注入 session/udid/state-dir/env ------------

// TestInvokeInjectsNodeValues：fake CLI 实际收到的 argv 与 env 都必须是节点
// 值——调用方参数里带不进 session/udid/state-dir；父进程的 AGENT_DEVICE_*
// 其余变量被清除、CI 被固定为 1。改坏 childEnv 的过滤或 buildCall 的固定
// flag 顺序都会在这里红。
func TestInvokeInjectsNodeValues(t *testing.T) {
	t.Setenv("AGENT_DEVICE_ROGUE", "leak")
	t.Setenv("CI", "0")
	a := startFake(t, []fakeStep{{Dir: "12-wait-1500", Map: map[string]string{"aru-probe-1": leaseSess}}})
	if _, err := a.Invoke("wait", bindParams(t, a, map[string]any{"ms": 1500})); err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	caps := readCapture(t, a)
	if len(caps) != 1 {
		t.Fatalf("invocations=%d want 1", len(caps))
	}
	wantArgv := []string{"wait", "1500", "--session", leaseSess, "--udid", a.cfg.Targets[0].Udid,
		"--json", "--daemon-transport", "socket", "--state-dir", a.cfg.StateDir}
	if !slices.Equal(caps[0].Argv, wantArgv) {
		t.Fatalf("argv=%q want %q", caps[0].Argv, wantArgv)
	}
	env := caps[0].Env
	if env["CI"] != "1" {
		t.Fatalf("env CI=%q want 1 (node value must win over inherited)", env["CI"])
	}
	if env["AGENT_DEVICE_NO_UPDATE_NOTIFIER"] != "1" {
		t.Fatalf("env AGENT_DEVICE_NO_UPDATE_NOTIFIER=%q want 1", env["AGENT_DEVICE_NO_UPDATE_NOTIFIER"])
	}
	if env["AGENT_DEVICE_HOME"] != a.cfg.StateDir || env["AGENT_DEVICE_CLAIMS_DIR"] != a.cfg.ClaimsDir {
		t.Fatalf("env HOME=%q CLAIMS=%q want node dirs", env["AGENT_DEVICE_HOME"], env["AGENT_DEVICE_CLAIMS_DIR"])
	}
	if _, ok := env["AGENT_DEVICE_ROGUE"]; ok {
		t.Fatal("inherited AGENT_DEVICE_ROGUE leaked into child env")
	}
}

// TestBindSessionGuards：调用方传入 session/udid/state-dir 被拒；缺 leaseID
// 被拒；未注入 session 的参数在 Invoke 处被拒（fake CLI 一次都不能被调到）。
func TestBindSessionGuards(t *testing.T) {
	for _, p := range []map[string]any{
		{"session": "other"}, {"udid": "evil"}, {"serial": "evil"},
		{"platform": "android"}, {"state-dir": "/tmp/evil"},
	} {
		if _, err := BindSession(mustJSON(t, p), leaseID); !proto.Is(err, proto.BAD_REQUEST) {
			t.Fatalf("BindSession(%v) err=%v want BAD_REQUEST", p, err)
		}
	}
	if _, err := BindSession([]byte(`{}`), ""); !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("empty lease id err=%v want BAD_REQUEST", err)
	}
	calls := 0
	a := newStub(func(string, []string, []string) ([]byte, error) {
		calls++
		return nil, nil
	})
	if _, err := a.Invoke("wait", []byte(`{"ms":10}`)); !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("Invoke without BindSession err=%v want BAD_REQUEST", err)
	}
	if calls != 0 {
		t.Fatalf("fake CLI was invoked %d times, want 0", calls)
	}
}

// --- 完成条件 6：至多一次 ---------------------------------------------------

// TestAtMostOnce：rc=137 空输出、非 JSON、success:false 三种情形 fake CLI
// 调用计数均为 1。给 run 加重试/循环会让 calls 变红。
func TestAtMostOnce(t *testing.T) {
	cases := []struct {
		name string
		out  []byte
		err  error
		tool string
		want string
	}{
		{"rc 137 empty output", recordingBytes(t, "44-wait-killed-cli", "stdout"), exitErr(137), "wait", proto.RESULT_UNKNOWN},
		{"non-JSON", []byte("not json"), nil, "wait", proto.RESULT_UNKNOWN},
		{"success false envelope", recordingBytes(t, "06-is-visible", "stdout"), exitErr(1), "is", proto.BAD_REQUEST},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			calls := 0
			a := newStub(func(string, []string, []string) ([]byte, error) {
				calls++
				return c.out, c.err
			})
			var params []byte
			if c.tool == "wait" {
				params = bindParams(t, a, map[string]any{"ms": 1500})
			} else {
				params = bindParams(t, a, map[string]any{"selector": "!!!"})
			}
			_, err := a.Invoke(c.tool, params)
			if !proto.Is(err, c.want) {
				t.Fatalf("err=%v want %s", err, c.want)
			}
			if calls != 1 {
				t.Fatalf("fake CLI call count=%d want 1", calls)
			}
		})
	}
}

// --- 完成 condition 7 + 失败映射 ------------------------------------------

// TestInvokeFailureReplays：回放真实失败录制（rc=1 + success:false），失败
// 只带上游 code/message；logPath/diagnosticId/宿主路径不得出现在返回错误里
// （完成 condition 7）。改坏 mapFailureEnvelope（比如带出 message 之外的
// 字段）会让 wantAbsent 断言红。
func TestInvokeFailureReplays(t *testing.T) {
	cases := []struct {
		name       string
		dir        string
		tool       string
		params     map[string]any
		want       string
		wantSub    []string
		wantAbsent []string
	}{
		{
			// 录制 36 的真实信封带 details.dispatched="unknown"，但 code 是
			// SESSION_NOT_FOUND（确定没执行）→ 维持 TOOL_UNAVAILABLE；只有
			// COMMAND_FAILED + unknown（录制 14）才归 RESULT_UNKNOWN。
			name: "session not found", dir: "36-close-again-session-not-found",
			tool: "type", params: map[string]any{"text": "x"},
			want:       proto.TOOL_UNAVAILABLE,
			wantSub:    []string{"SESSION_NOT_FOUND"},
			wantAbsent: []string{"logPath", "7affe558", "diagnosticId"},
		},
		{
			name: "invalid args maps BAD_REQUEST", dir: "06-is-visible",
			tool: "is", params: map[string]any{"selector": "!!!"},
			want:       proto.BAD_REQUEST,
			wantSub:    []string{"INVALID_ARGS", "is requires a selector expression"},
			wantAbsent: []string{"mwi03w7k"},
		},
		{
			name: "device in use", dir: "34-open-s2-conflict",
			tool: "open", params: map[string]any{"bundle_id": "com.apple.MobileAddressBook"},
			want:    proto.TOOL_UNAVAILABLE,
			wantSub: []string{"DEVICE_IN_USE"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := newStub(func(string, []string, []string) ([]byte, error) {
				return recordingBytes(t, c.dir, "stdout"), exitErr(1)
			})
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

// TestPressDispatchUnknownIsResultUnknown：回放真机录制 14（press 已派发但
// 上游无法确认是否执行，details.dispatched="unknown"）→ RESULT_UNKNOWN，
// 与被杀进程同码同形状，且至多一次不再派发。改坏 mapFailureEnvelope 对
// details.dispatched 的识别（回落 TOOL_UNAVAILABLE）会让本测试红。
func TestPressDispatchUnknownIsResultUnknown(t *testing.T) {
	home := agentdevicefake.Recording(t, pinnedEmuTestdata, "01-snapshot-home", "stdout")
	again := agentdevicefake.Recording(t, pinnedEmuTestdata, "02-snapshot-home-again", "stdout")
	drift := agentdevicefake.Recording(t, pinnedEmuTestdata, "14-press-pinned-drift-home", "stdout")
	calls := 0
	a := newStub(func(_ string, argv []string, _ []string) ([]byte, error) {
		calls++
		if argv[0] == "snapshot" {
			if calls == 1 {
				return home, nil
			}
			return again, nil
		}
		return drift, exitErr(1)
	})
	a.resource = decl.ResourceAndroidEmu
	a.cfg.Targets = []Target{{Resource: decl.ResourceAndroidEmu, Platform: platformAndroid, Serial: fakeSerial}}
	if _, err := a.Invoke("snapshot", bindParams(t, a, nil)); err != nil {
		t.Fatal(err)
	}
	_, err := a.Invoke("press", bindParams(t, a, map[string]any{"ref": "@e11"}))
	if !proto.Is(err, proto.RESULT_UNKNOWN) {
		t.Fatalf("err=%v want RESULT_UNKNOWN", err)
	}
	if !strings.Contains(err.Error(), "outcome unknown") {
		t.Fatalf("err=%v want outcome unknown shape", err)
	}
	for _, absent := range []string{"logPath", "diagnosticId"} {
		if strings.Contains(err.Error(), absent) {
			t.Fatalf("err=%v must not contain %q", err, absent)
		}
	}
	if calls != 3 {
		t.Fatalf("calls=%d want 3 (snapshot+internal snapshot+press, no retry)", calls)
	}
}

// --- 完成 condition 8：screenshot ------------------------------------------

const shotToken = "<HOME>/.aru-agentdevice-probe/artifacts/aru-shot-form.png"

// TestInvokeScreenshot：data.path 与节点分配路径一致 → 成功且落盘字节等于
// 录制 PNG；不一致 → 失败（录制 13-screenshot-form 形状）。改坏
// verifyScreenshot 的路径比对会让 mismatch 子测试不再红。
func TestInvokeScreenshot(t *testing.T) {
	t.Run("path match succeeds and file bytes match recording", func(t *testing.T) {
		a := startFake(t, []fakeStep{{
			Dir:   "13-screenshot-form",
			Map:   map[string]string{"aru-probe-1": leaseSess},
			Subst: map[string]int{shotToken: 1}, WriteFile: map[string]string{shotToken: "files/aru-shot-form.png"},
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
		want := recordingBytes(t, "13-screenshot-form", "files", "aru-shot-form.png")
		if !bytes.Equal(got, want) {
			t.Fatalf("screenshot bytes differ from recording: got %d bytes want %d", len(got), len(want))
		}
	})
	t.Run("path mismatch fails", func(t *testing.T) {
		a := startFake(t, []fakeStep{{Dir: "13-screenshot-form", Map: map[string]string{"aru-probe-1": leaseSess},
			Subst: map[string]int{shotToken: 1}, StdoutRaw: true}})
		_, err := a.Invoke("screenshot", bindParams(t, a, nil))
		if !proto.Is(err, proto.TOOL_UNAVAILABLE) {
			t.Fatalf("err=%v want TOOL_UNAVAILABLE", err)
		}
	})
}

// --- 声明与白名单一致性 ------------------------------------------------------

// TestDeclMatchesWhitelist：decl schema 与 Go 侧 actions 白名单必须一致
// （参数集合、类型、枚举、required、additionalProperties:false）。只改一边
// 会让本测试红。
func TestDeclMatchesWhitelist(t *testing.T) {
	declNames := make([]string, 0, len(decl.Declaration.Actions))
	for _, a := range decl.Declaration.Actions {
		declNames = append(declNames, a.Name)
	}
	specNames := make([]string, 0, len(actions))
	for name := range actions {
		specNames = append(specNames, name)
	}
	slices.Sort(declNames)
	slices.Sort(specNames)
	if !slices.Equal(declNames, specNames) {
		t.Fatalf("decl actions=%v whitelist=%v", declNames, specNames)
	}
	for _, a := range decl.Declaration.Actions {
		props, ok := a.InputSchema["properties"].(map[string]any)
		if !ok {
			t.Fatalf("action %s schema has no properties", a.Name)
		}
		spec := actions[a.Name]
		if len(props) != len(spec.params) {
			t.Fatalf("action %s: schema params %d whitelist %d", a.Name, len(props), len(spec.params))
		}
		for name, raw := range props {
			ps, ok := spec.params[name]
			if !ok {
				t.Fatalf("action %s: schema param %s not whitelisted", a.Name, name)
			}
			p, _ := raw.(map[string]any)
			if p["type"] != ps.kind {
				t.Fatalf("action %s param %s: schema type=%v whitelist kind=%s", a.Name, name, p["type"], ps.kind)
			}
			if ps.enum != nil {
				declEnum, err := json.Marshal(p["enum"])
				if err != nil || !bytes.Equal(declEnum, mustJSON(t, ps.enum)) {
					t.Fatalf("action %s param %s: enum mismatch", a.Name, name)
				}
			}
		}
		var reqJSON []byte
		if raw, ok := a.InputSchema["required"]; ok && raw != nil {
			reqJSON, _ = json.Marshal(raw)
		} else {
			reqJSON = []byte("null")
		}
		if !bytes.Equal(reqJSON, mustJSON(t, spec.required)) {
			t.Fatalf("action %s: schema required=%s whitelist %s", a.Name, reqJSON, mustJSON(t, spec.required))
		}
		if a.InputSchema["additionalProperties"] != false {
			t.Fatalf("action %s: additionalProperties must be false", a.Name)
		}
	}
}

// TestValidationRules 锁参数校验规则：ref 严格 @e<N>；is 拒裸 ref（完成
// condition 10）；bundle id 反向域名；wait 1..30000；amount (0,1]；未知参数
// 拒绝。这些规则改松会让对应子测试红。
func TestValidationRules(t *testing.T) {
	a := newStub(func(string, []string, []string) ([]byte, error) {
		return []byte(`{"success":true,"data":{}}`), nil
	})
	invoke := func(tool string, params map[string]any) error {
		_, err := a.Invoke(tool, bindParams(t, a, params))
		return err
	}
	if err := invoke("is", map[string]any{"selector": "@e4"}); !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("is bare ref err=%v want BAD_REQUEST", err)
	}
	if err := invoke("get", map[string]any{"ref": "e12"}); !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("ref without @ err=%v want BAD_REQUEST", err)
	}
	if err := invoke("get", map[string]any{"ref": "@e12x"}); !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("ref with suffix err=%v want BAD_REQUEST", err)
	}
	if err := invoke("open", map[string]any{"bundle_id": "not-a-bundle"}); !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("bad bundle id err=%v want BAD_REQUEST", err)
	}
	if err := invoke("wait", map[string]any{"ms": 30001}); !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("wait over cap err=%v want BAD_REQUEST", err)
	}
	if err := invoke("wait", map[string]any{"ms": 0}); !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("wait zero err=%v want BAD_REQUEST", err)
	}
	if err := invoke("scroll", map[string]any{"direction": "down", "amount": 1.5}); !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("amount over 1 err=%v want BAD_REQUEST", err)
	}
	if err := invoke("scroll", map[string]any{"direction": "up", "amount": 0.4}); !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("unrecorded direction err=%v want BAD_REQUEST", err)
	}
	if err := invoke("press", map[string]any{"ref": "@e4", "settle": false}); !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("undeclared settle param err=%v want BAD_REQUEST", err)
	}
	if err := invoke("close", nil); !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("close must not be an action: err=%v want BAD_REQUEST", err)
	}
}
