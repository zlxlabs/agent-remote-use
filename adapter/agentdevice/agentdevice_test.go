package agentdevice

// 假上游与测试基础设施：
//   - 子进程假 CLI = shell 包装脚本 + 本测试二进制的 helper 进程（ARU_TEST_*
//     环境变量驱动，参照 adapter/webbridge/webbridge_restart_test.go 的模式）。
//     helper 按场景文件逐步回放 adapter/agentdevice/testdata/0.21.37/ 的原样
//     字节；收到的 argv 归一化（配置值→录制占位符）后与 argv.json 逐元素比对，
//     遇到未录制的 argv 形状直接失败（AGENTS.md 测试规约）。
//   - in-process execer 注入用于 envelope 解析与回收视图故障测试；注入字节
//     全部来自真实录制，「故障」是录制的最小编辑派生（改一位版本号、截断、
//     owner.session 换成非字符串），因为 0.21.37 的 device status 只录到过
//     成功形状，失败/损坏形状在 testdata 里不存在。
//
// 时序：全部路径至多一次、无重试、无轮询，没有需要注入的时钟/暂停点；
// 子进程超时经 execer 注入或 context 超时覆盖，测试不真睡。

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/adapter/agentdevice/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

const (
	testdataDir = "testdata/0.21.37"
	leaseID     = "l1"
	leaseSess   = "aru-" + leaseID

	fakeEnvMarker   = "ARU_TEST_AGENTDEVICE_FAKE"
	fakeEnvScenario = "ARU_TEST_AGENTDEVICE_SCENARIO"
	fakeEnvCapture  = "ARU_TEST_AGENTDEVICE_CAPTURE"
	fakeEnvStep     = "ARU_TEST_AGENTDEVICE_STEP"
)

// fakeStep 是场景文件里的一步：Dir 是 testdata 录制目录；Map 把录制的
// session 名与本测试的 session 名双向替换（argv 比对用录制名，stdout 回放
// 换成本测试名）；Subst 把录制里的 token（截图分配路径）映射到收到 argv 的
// 下标，argv 比对按 token 认同、stdout 回放替换为实际收到的值；WriteFile
// 让假 CLI 把录制的 PNG 复制到替换后的目标路径（模拟上游写文件）；Fault
// 是录制的最小编辑派生故障（见 applyFault）。
type fakeStep struct {
	Dir       string            `json:"dir"`
	Map       map[string]string `json:"map,omitempty"`
	Subst     map[string]int    `json:"subst,omitempty"`
	WriteFile map[string]string `json:"write_file,omitempty"`
	// StdoutRaw 为 true 时 subst 只用于 argv 比对，stdout 保留录制 token：
	// 用于 data.path 与节点分配路径不一致的负例（argv 仍是录制形状，响应里
	// 的路径是另一个真实录制值的 token）。
	StdoutRaw bool   `json:"stdout_raw,omitempty"`
	Fault     string `json:"fault,omitempty"`
}

type fakeScenario struct {
	Udid     string     `json:"udid"`
	StateDir string     `json:"state_dir"`
	Steps    []fakeStep `json:"steps"`
}

type fakeCapture struct {
	Argv []string          `json:"argv"`
	Env  map[string]string `json:"env"`
}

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
	b, err := os.ReadFile(filepath.Join(append([]string{testdataDir}, parts...)...))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// exitErr 造一个携带指定退出码的真实 *exec.ExitError，供注入 execer 用。
func exitErr(code int) error {
	return exec.Command("sh", "-c", "exit "+strconv.Itoa(code)).Run()
}

// startFake 装好子进程假 CLI（包装脚本 + 场景文件 + 步进计数 + 捕获文件）
// 并返回接好配置的适配器。
func startFake(t *testing.T, steps []fakeStep) *Adapter {
	t.Helper()
	dir := t.TempDir()
	cfg := Config{
		Bin:       filepath.Join(dir, "agent-device-fake"),
		Udid:      "UDIDTEST0001",
		StateDir:  filepath.Join(dir, "state"),
		ClaimsDir: filepath.Join(dir, "claims"),
	}
	script := "#!/bin/sh\nexec \"" + os.Args[0] + "\" -test.run='^TestAgentDeviceFakeCLIProcess$' -- \"$@\"\n"
	if err := os.WriteFile(cfg.Bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	scenarioPath := filepath.Join(dir, "scenario.json")
	sc := fakeScenario{Udid: cfg.Udid, StateDir: cfg.StateDir, Steps: steps}
	if err := os.WriteFile(scenarioPath, mustJSON(t, sc), 0o600); err != nil {
		t.Fatal(err)
	}
	capturePath := filepath.Join(dir, "capture.jsonl")
	stepPath := filepath.Join(dir, "step")
	if err := os.WriteFile(stepPath, []byte("0"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(fakeEnvMarker, "1")
	t.Setenv(fakeEnvScenario, scenarioPath)
	t.Setenv(fakeEnvCapture, capturePath)
	t.Setenv(fakeEnvStep, stepPath)
	t.Cleanup(func() { os.Setenv(fakeEnvMarker, "") })
	a, err := New(cfg, dir)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func readCapture(t *testing.T, adapter *Adapter) []fakeCapture {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(adapter.DataDir, "capture.jsonl"))
	if err != nil {
		t.Fatalf("fake CLI capture missing (child did not run?): %v", err)
	}
	var out []fakeCapture
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line == "" {
			continue
		}
		var c fakeCapture
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			t.Fatalf("capture line: %v", err)
		}
		out = append(out, c)
	}
	return out
}

func bindParams(t *testing.T, a *Adapter, params map[string]any) []byte {
	t.Helper()
	b, err := BindSession(mustJSON(t, params), leaseID)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// --- helper 进程（假 CLI）本体 -------------------------------------------

// TestAgentDeviceFakeCLIProcess 是 helper 进程入口：正常 go test 运行时
// 标记环境变量为空，直接返回。子进程里 os.Exit 直接结束，避免 testing
// 框架往 stdout 追加任何字节（回放字节必须原样）。
func TestAgentDeviceFakeCLIProcess(t *testing.T) {
	if os.Getenv(fakeEnvMarker) == "" {
		return
	}
	os.Exit(runFakeCLI())
}

func runFakeCLI() int {
	scenarioPath := os.Getenv(fakeEnvScenario)
	capturePath := os.Getenv(fakeEnvCapture)
	stepPath := os.Getenv(fakeEnvStep)
	if scenarioPath == "" || capturePath == "" || stepPath == "" {
		fmt.Fprintln(os.Stderr, "fake CLI: missing ARU_TEST_AGENTDEVICE_* env")
		return 90
	}
	b, err := os.ReadFile(scenarioPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake CLI: read scenario:", err)
		return 90
	}
	var sc fakeScenario
	if json.Unmarshal(b, &sc) != nil {
		fmt.Fprintln(os.Stderr, "fake CLI: decode scenario:", err)
		return 90
	}
	idxB, err := os.ReadFile(stepPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake CLI: read step index:", err)
		return 90
	}
	idx, err := strconv.Atoi(strings.TrimSpace(string(idxB)))
	if err != nil || idx < 0 {
		fmt.Fprintln(os.Stderr, "fake CLI: bad step index:", string(idxB))
		return 90
	}
	if idx >= len(sc.Steps) {
		fmt.Fprintf(os.Stderr, "fake CLI: unexpected invocation #%d (scenario has %d steps)\n", idx, len(sc.Steps))
		return 91
	}
	step := sc.Steps[idx]
	_ = os.WriteFile(stepPath, []byte(strconv.Itoa(idx+1)), 0o600)

	// 包装脚本传了 "-test.run=... --"，真实 argv 从下标 3 开始。
	args := os.Args[3:]
	captureInvocation(capturePath, args)

	want, err := recordedArgv(step.Dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake CLI:", err)
		return 90
	}
	got := normalizeArgs(sc, step, args)
	if !slices.Equal(got, want) {
		fmt.Fprintf(os.Stderr, "fake CLI argv mismatch (unrecorded shape):\n got %q\nwant %q\n", got, want)
		return 92
	}

	recDir := filepath.Join(testdataDir, step.Dir)
	stdout, err := os.ReadFile(filepath.Join(recDir, "stdout"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake CLI:", err)
		return 90
	}
	stderr, _ := os.ReadFile(filepath.Join(recDir, "stderr"))
	rcB, err := os.ReadFile(filepath.Join(recDir, "rc"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake CLI:", err)
		return 90
	}
	rc, err := strconv.Atoi(strings.TrimSpace(string(rcB)))
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake CLI: bad rc:", string(rcB))
		return 90
	}

	subst := map[string]string{}
	for token, argIdx := range step.Subst {
		if argIdx < 0 || argIdx >= len(args) {
			fmt.Fprintln(os.Stderr, "fake CLI: subst index out of range")
			return 90
		}
		subst[token] = args[argIdx]
	}
	if step.StdoutRaw {
		subst = nil
	}
	stdout = applyFault(applyReplay(stdout, step, subst), step.Fault)
	for token, src := range step.WriteFile {
		target, ok := subst[token]
		if !ok {
			fmt.Fprintln(os.Stderr, "fake CLI: write_file token without subst:", token)
			return 90
		}
		data, err := os.ReadFile(filepath.Join(recDir, src))
		if err != nil {
			fmt.Fprintln(os.Stderr, "fake CLI:", err)
			return 90
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			fmt.Fprintln(os.Stderr, "fake CLI:", err)
			return 90
		}
		if err := os.WriteFile(target, data, 0o600); err != nil {
			fmt.Fprintln(os.Stderr, "fake CLI:", err)
			return 90
		}
	}
	os.Stdout.Write(stdout)
	os.Stderr.Write(stderr)
	return rc
}

func captureInvocation(capturePath string, args []string) {
	env := map[string]string{}
	for _, kv := range os.Environ() {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if strings.HasPrefix(k, "AGENT_DEVICE_") || k == "CI" {
			env[k] = v
		}
	}
	line, err := json.Marshal(fakeCapture{Argv: args, Env: env})
	if err != nil {
		return
	}
	f, err := os.OpenFile(capturePath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	f.Write(append(line, '\n'))
}

// normalizeArgs 把收到的 argv 归一化成录制占位符形状：配置值换成占位符、
// 本测试 session 换成录制 session、Subst 命中的下标整体换成录制 token。
func normalizeArgs(sc fakeScenario, step fakeStep, args []string) []string {
	substIdx := map[int]string{}
	for token, idx := range step.Subst {
		substIdx[idx] = token
	}
	// Map 的键是录制 session 名、值是本测试 session 名：argv 比对时把收到的
	// 本测试名换回录制名。
	out := make([]string, len(args))
	for i, a := range args {
		if tok, ok := substIdx[i]; ok {
			out[i] = tok
			continue
		}
		a = strings.ReplaceAll(a, sc.Udid, "<UDID>")
		a = strings.ReplaceAll(a, sc.StateDir, "@STATE@")
		for rec, ours := range step.Map {
			a = strings.ReplaceAll(a, ours, rec)
		}
		a = strings.ReplaceAll(a, "<HOME>/.aru-agentdevice-probe/state-ceiling", "@STATE@")
		a = strings.ReplaceAll(a, "<HOME>/.aru-agentdevice-probe/state", "@STATE@")
		out[i] = a
	}
	return out
}

// recordedArgv 返回录制 argv 去掉 argv[0]（二进制路径）后的形状，state-dir
// 归一化为 @STATE@（录制 50d 的 state-ceiling 与其余录制的 state 同义）。
func recordedArgv(dir string) ([]string, error) {
	var argv []string
	b, err := os.ReadFile(filepath.Join(testdataDir, dir, "argv.json"))
	if err != nil {
		return nil, err
	}
	if json.Unmarshal(b, &argv) != nil || len(argv) == 0 {
		return nil, fmt.Errorf("bad argv.json in %s", dir)
	}
	out := make([]string, 0, len(argv)-1)
	for _, a := range argv[1:] {
		a = strings.ReplaceAll(a, "<HOME>/.aru-agentdevice-probe/state-ceiling", "@STATE@")
		a = strings.ReplaceAll(a, "<HOME>/.aru-agentdevice-probe/state", "@STATE@")
		out = append(out, a)
	}
	return out, nil
}

// applyReplay 对录制 stdout 做 session/路径替换；断言侧与假 CLI 共用同一
// 份实现，避免期望值与回放行为漂移。
func applyReplay(stdout []byte, step fakeStep, subst map[string]string) []byte {
	for rec, ours := range step.Map {
		stdout = bytes.ReplaceAll(stdout, []byte(rec), []byte(ours))
	}
	for token, val := range subst {
		stdout = bytes.ReplaceAll(stdout, []byte(token), []byte(val))
	}
	return stdout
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
		_, err := New(Config{Bin: filepath.Join(t.TempDir(), "absent"), Udid: "u", StateDir: "/s", ClaimsDir: "/c"}, "")
		if !proto.Is(err, proto.TOOL_UNAVAILABLE) {
			t.Fatalf("err=%v want TOOL_UNAVAILABLE", err)
		}
	})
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
	wantArgv := []string{"wait", "1500", "--session", leaseSess, "--udid", a.cfg.Udid,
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
		{"session": "other"}, {"udid": "evil"}, {"state-dir": "/tmp/evil"},
	} {
		if _, err := BindSession(mustJSON(t, p), leaseID); !proto.Is(err, proto.BAD_REQUEST) {
			t.Fatalf("BindSession(%v) err=%v want BAD_REQUEST", p, err)
		}
	}
	if _, err := BindSession([]byte(`{}`), ""); !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("empty lease id err=%v want BAD_REQUEST", err)
	}
	calls := 0
	a := &Adapter{cfg: Config{Bin: "unused"}, execer: func(string, []string, []string) ([]byte, error) {
		calls++
		return nil, nil
	}}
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
		{"success false envelope", recordingBytes(t, "14-press-done-settle", "stdout"), exitErr(1), "press", proto.TOOL_UNAVAILABLE},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			calls := 0
			a := &Adapter{cfg: Config{Bin: "unused"}, execer: func(string, []string, []string) ([]byte, error) {
				calls++
				return c.out, c.err
			}}
			var params []byte
			if c.tool == "wait" {
				params = bindParams(t, a, map[string]any{"ms": 1500})
			} else {
				params = bindParams(t, a, map[string]any{"ref": "@e5"})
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
			name: "expired ref frame COMMAND_FAILED", dir: "14-press-done-settle",
			tool: "press", params: map[string]any{"ref": "@e5"},
			want:       proto.TOOL_UNAVAILABLE,
			wantSub:    []string{"COMMAND_FAILED", "expired ref frame"},
			wantAbsent: []string{"logPath", "9d4a708a", "diagnosticId"},
		},
		{
			name: "session not found", dir: "36-close-again-session-not-found",
			tool: "fill", params: map[string]any{"ref": "@e13", "text": "x"},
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
			a := &Adapter{cfg: Config{Bin: "unused"}, execer: func(string, []string, []string) ([]byte, error) {
				return recordingBytes(t, c.dir, "stdout"), exitErr(1)
			}}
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
	a := &Adapter{cfg: Config{Bin: "unused"}, execer: func(string, []string, []string) ([]byte, error) {
		return []byte(`{"success":true,"data":{}}`), nil
	}}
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
