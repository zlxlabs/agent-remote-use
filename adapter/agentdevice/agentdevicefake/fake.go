// Package agentdevicefake 是 agentdevice 适配器的假上游：按场景文件逐步
// 回放 adapter/agentdevice/testdata/0.21.37/ 的原样字节，收到的 argv 归一化
// （配置值→录制占位符）后与录制 argv.json 逐元素比对，遇到未录制的 argv
// 形状直接失败并把失配详情写进 mismatch.log（消费测试的失败信息带出该文件）。
//
// 两种启动模式共用同一套回放引擎：
//   - helper 进程模式（Start，Opts.Bin 为空）：包装脚本 exec 消费方测试
//     二进制的 TestAgentDeviceFakeCLIProcess（消费者须在测试文件里声明该
//     测试函数并调 Run），适合与适配器同进程的测试（adapter/agentdevice、
//     node 包）。
//   - 独立二进制模式（Start，Opts.Bin 指向预构建的
//     agentdevicefake/testdata/fakeagentdevice 二进制）：适合 cmd/aru e2e——
//     那里假 CLI 由独立的 aru 节点进程 spawn，且测试二进制的 TestMain 每次
//     执行都要 go build，不能当 helper 用。
//
// 仅测试代码可 import 本包（消费者：adapter/agentdevice、node、cmd/aru 三处
// 测试）；生产代码不得 import。
package agentdevicefake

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
)

// 环境变量把假 CLI 进程接回场景文件：marker 是普通 go test 运行（非 helper
// 进程）的哨兵，scenario/capture/step 指向 Start 布下的文件。
const (
	EnvMarker   = "ARU_TEST_AGENTDEVICE_FAKE"
	EnvScenario = "ARU_TEST_AGENTDEVICE_SCENARIO"
	EnvCapture  = "ARU_TEST_AGENTDEVICE_CAPTURE"
	EnvStep     = "ARU_TEST_AGENTDEVICE_STEP"
)

// helperTestName 是 helper 进程模式下消费方测试二进制必须声明的测试函数名
// （包装脚本 -test.run 精确锚定它）。
const helperTestName = "TestAgentDeviceFakeCLIProcess"

// Step 是场景文件里的一步：Dir 是 testdata 录制目录；Map 把录制的 session 名
// 与本测试的 session 名双向替换（argv 比对用录制名，stdout 回放换成本测试
// 名）；Subst 把录制里的 token（截图分配路径）映射到收到 argv 的下标，argv
// 比对按 token 认同、stdout 回放替换为实际收到的值；WriteFile 让假 CLI 把
// 录制的 PNG 复制到替换后的目标路径（模拟上游写文件）；Fault 是录制的最小
// 编辑派生故障（见 ApplyFault）。
type Step struct {
	Dir string `json:"dir"`
	// Recordings 非空时覆盖场景级 testdata 根，用来在同一次假 CLI 会话里
	// 混回放 0.21.37 / 0.21.37-android / 0.21.37-pinned。
	Recordings string            `json:"recordings,omitempty"`
	Map        map[string]string `json:"map,omitempty"`
	Subst      map[string]int    `json:"subst,omitempty"`
	WriteFile  map[string]string `json:"write_file,omitempty"`
	// StdoutRaw 为 true 时 subst 只用于 argv 比对，stdout 保留录制 token：
	// 用于 data.path 与节点分配路径不一致的负例（argv 仍是录制形状，响应里
	// 的路径是另一个真实录制值的 token）。
	StdoutRaw bool   `json:"stdout_raw,omitempty"`
	Fault     string `json:"fault,omitempty"`
}

// scenario 是场景文件（scenario.json）的形状，Start/WriteScenario 落盘、
// 假 CLI 进程读取。Recordings 是 testdata/0.21.37 的路径（消费方按自己包
// 的 cwd 传入）；Udid/StateDir 是节点配置值，argv 归一化时换成录制占位符。
type scenario struct {
	Recordings string `json:"recordings"`
	Udid       string `json:"udid"`
	Serial     string `json:"serial,omitempty"`
	StateDir   string `json:"state_dir"`
	Steps      []Step `json:"steps"`
}

// Capture 是假 CLI 对一次调用的记录：实际收到的 argv 与 AGENT_DEVICE_*/CI
// 环境（跨边界断言的数据源）。
type Capture struct {
	Argv []string          `json:"argv"`
	Env  map[string]string `json:"env"`
}

// Opts 是 Start 的入参。Dir 为空取 t.TempDir()；Bin 为空走 helper 进程模式，
// 非 Bin 指向预构建的独立假 CLI 二进制。
type Opts struct {
	Dir        string
	Recordings string // testdata 根路径，消费方按自己包的 cwd 传入
	Udid       string // 节点将配置的 udid（argv 归一化占位来源）
	Serial     string // 安卓 serial（与 Udid 一样归一成 @DEVICE@）
	StateDir   string // 节点将配置的 state_dir（argv 归一化占位来源）
	Bin        string // 独立模式：预构建的 fakeagentdevice 二进制路径
	Steps      []Step
}

// Layout 是一套假 CLI 安装的落盘位置与节点配置值：Bin/Udid/StateDir/
// ClaimsDir 直接填进 agentdevice.Config 或 agentdevice.json；CapturePath
// 是调用记录；Recordings 供 WriteScenario 重写场景与消费测试读录制文件。
type Layout struct {
	Dir          string
	Bin          string
	Udid         string
	Serial       string
	StateDir     string
	ClaimsDir    string
	Recordings   string
	ScenarioPath string
	CapturePath  string
	MismatchPath string
}

// Start 布好一套假 CLI（场景文件 + 步进计数 + 捕获文件 + 启动脚本或直用
// 预构建二进制），经 t.Setenv 把环境接给适配器的子进程，并注册 mismatch
// 自检：测试结束时 mismatch.log 非空（出现未录制形状/基础设施故障）即让
// 测试失败并带出详情。
func Start(t *testing.T, o Opts) Layout {
	t.Helper()
	dir := o.Dir
	if dir == "" {
		dir = t.TempDir()
	}
	bin := o.Bin
	if bin == "" {
		bin = filepath.Join(dir, "agent-device-fake")
		script := "#!/bin/sh\nexec \"" + os.Args[0] + "\" -test.run='^" + helperTestName + "$' -- \"$@\"\n"
		if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	lk := Layout{
		Dir:          dir,
		Bin:          bin,
		Udid:         o.Udid,
		Serial:       o.Serial,
		StateDir:     o.StateDir,
		ClaimsDir:    filepath.Join(dir, "claims"),
		Recordings:   o.Recordings,
		ScenarioPath: filepath.Join(dir, "scenario.json"),
		CapturePath:  filepath.Join(dir, "capture.jsonl"),
		MismatchPath: filepath.Join(dir, "mismatch.log"),
	}
	WriteScenario(t, lk, o.Steps)
	if err := os.WriteFile(filepath.Join(dir, "step"), []byte("0"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvMarker, "1")
	t.Setenv(EnvScenario, lk.ScenarioPath)
	t.Setenv(EnvCapture, lk.CapturePath)
	t.Setenv(EnvStep, filepath.Join(dir, "step"))
	t.Cleanup(func() {
		b, err := os.ReadFile(lk.MismatchPath)
		if err == nil && len(bytes.TrimSpace(b)) > 0 {
			t.Errorf("fake agent-device CLI hit an unrecorded shape or infra failure:\n%s", b)
		}
	})
	return lk
}

// WriteScenario 写（或重写）场景文件。步进计数器是独立文件，重写场景不
// 归零计数——e2e 在拿到租约 ID 后重写场景、补全后续步骤即依赖这一点。
func WriteScenario(t *testing.T, lk Layout, steps []Step) {
	t.Helper()
	b, err := json.Marshal(scenario{
		Recordings: lk.Recordings,
		Udid:       lk.Udid,
		Serial:     lk.Serial,
		StateDir:   lk.StateDir,
		Steps:      steps,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lk.ScenarioPath, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// ReadCaptures 读回假 CLI 记录的全部调用（argv/env），供跨边界断言。
func ReadCaptures(t *testing.T, lk Layout) []Capture {
	t.Helper()
	b, err := os.ReadFile(lk.CapturePath)
	if err != nil {
		t.Fatalf("fake CLI capture missing (child did not run?): %v", err)
	}
	var out []Capture
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line == "" {
			continue
		}
		var c Capture
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			t.Fatalf("capture line: %v", err)
		}
		out = append(out, c)
	}
	return out
}

// Recording 读一个录制文件的原样字节。
func Recording(t *testing.T, recordings string, parts ...string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(append([]string{recordings}, parts...)...))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Run 是假 CLI 进程入口：helper 进程模式由消费方测试函数
// TestAgentDeviceFakeCLIProcess 在标记环境变量非空时 os.Exit(Run())；
// 独立二进制模式由 agentdevicefake/testdata/fakeagentdevice 的 main 调用。
// 返回值是 CLI 退出码：90=基础设施故障（场景/录制不可读）、91=调用次数超出
// 场景、92=argv 形状与录制不符；三者都先把详情追加进 mismatch.log。
func Run() int {
	scenarioPath := os.Getenv(EnvScenario)
	capturePath := os.Getenv(EnvCapture)
	stepPath := os.Getenv(EnvStep)
	if scenarioPath == "" || capturePath == "" || stepPath == "" {
		fmt.Fprintln(os.Stderr, "fake CLI: missing ARU_TEST_AGENTDEVICE_* env")
		return 90
	}
	b, err := os.ReadFile(scenarioPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake CLI: read scenario:", err)
		return 90
	}
	var sc scenario
	if err := json.Unmarshal(b, &sc); err != nil {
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
		msg := fmt.Sprintf("unexpected invocation #%d (scenario has %d steps)", idx, len(sc.Steps))
		writeMismatch(capturePath, msg)
		fmt.Fprintln(os.Stderr, "fake CLI:", msg)
		return 91
	}
	step := sc.Steps[idx]
	_ = os.WriteFile(stepPath, []byte(strconv.Itoa(idx+1)), 0o600)

	// helper 进程模式的包装脚本传了 "-test.run=... --"，真实 argv 从下标 3
	// 开始；独立二进制模式没有这段前缀。
	args := os.Args[1:]
	if i := slices.Index(args, "--"); i >= 0 && sliceHasPrefix(args, "-test.run=") {
		args = args[i+1:]
	}
	captureInvocation(capturePath, args)

	recRoot := stepRecordings(sc, step)
	want, err := recordedArgv(recRoot, step.Dir)
	if err != nil {
		writeMismatch(capturePath, "read recording: "+err.Error())
		fmt.Fprintln(os.Stderr, "fake CLI:", err)
		return 90
	}
	got := normalizeArgs(sc, step, args)
	if !slices.Equal(got, want) {
		msg := fmt.Sprintf("argv mismatch (unrecorded shape) at step %d (%s):\n got %q\nwant %q", idx, step.Dir, got, want)
		writeMismatch(capturePath, msg)
		fmt.Fprintln(os.Stderr, "fake CLI", msg)
		return 92
	}

	recDir := filepath.Join(recRoot, step.Dir)
	stdout, err := os.ReadFile(filepath.Join(recDir, "stdout"))
	if err != nil {
		writeMismatch(capturePath, "read recording stdout: "+err.Error())
		fmt.Fprintln(os.Stderr, "fake CLI:", err)
		return 90
	}
	stderr, _ := os.ReadFile(filepath.Join(recDir, "stderr"))
	rcB, err := os.ReadFile(filepath.Join(recDir, "rc"))
	if err != nil {
		writeMismatch(capturePath, "read recording rc: "+err.Error())
		fmt.Fprintln(os.Stderr, "fake CLI:", err)
		return 90
	}
	rc, err := strconv.Atoi(strings.TrimSpace(string(rcB)))
	if err != nil {
		writeMismatch(capturePath, "bad rc in recording: "+string(rcB))
		fmt.Fprintln(os.Stderr, "fake CLI: bad rc:", string(rcB))
		return 90
	}

	subst := map[string]string{}
	for token, argIdx := range step.Subst {
		if argIdx < 0 || argIdx >= len(args) {
			writeMismatch(capturePath, fmt.Sprintf("subst index out of range: token %q index %d (argv len %d)", token, argIdx, len(args)))
			fmt.Fprintln(os.Stderr, "fake CLI: subst index out of range")
			return 90
		}
		subst[token] = args[argIdx]
	}
	if step.StdoutRaw {
		subst = nil
	}
	stdout = ApplyFault(Replay(stdout, step, subst), step.Fault)
	for token, src := range step.WriteFile {
		target, ok := subst[token]
		if !ok {
			writeMismatch(capturePath, fmt.Sprintf("write_file token without subst: %q", token))
			fmt.Fprintln(os.Stderr, "fake CLI: write_file token without subst:", token)
			return 90
		}
		data, err := os.ReadFile(filepath.Join(recDir, src))
		if err != nil {
			writeMismatch(capturePath, "read recording file: "+err.Error())
			fmt.Fprintln(os.Stderr, "fake CLI:", err)
			return 90
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			writeMismatch(capturePath, "mkdir for recorded file: "+err.Error())
			fmt.Fprintln(os.Stderr, "fake CLI:", err)
			return 90
		}
		if err := os.WriteFile(target, data, 0o600); err != nil {
			writeMismatch(capturePath, "write recorded file: "+err.Error())
			fmt.Fprintln(os.Stderr, "fake CLI:", err)
			return 90
		}
	}
	os.Stdout.Write(stdout)
	os.Stderr.Write(stderr)
	return rc
}

// sliceHasPrefix 报告 args 首个元素是否以 prefix 开头（helper 模式包装脚本
// 的 -test.run= 标志）。
func sliceHasPrefix(args []string, prefix string) bool {
	return len(args) > 0 && strings.HasPrefix(args[0], prefix)
}

// writeMismatch 把一次失配/基础设施故障追加进 mismatch.log（与 capture 同
// 目录），消费测试失败信息据此带出详情。
func writeMismatch(capturePath, msg string) {
	logPath := filepath.Join(filepath.Dir(capturePath), "mismatch.log")
	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "---\n%s\n", msg)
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
	line, err := json.Marshal(Capture{Argv: args, Env: env})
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
func normalizeArgs(sc scenario, step Step, args []string) []string {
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
		if sc.Udid != "" {
			a = strings.ReplaceAll(a, sc.Udid, "@DEVICE@")
		}
		if sc.Serial != "" {
			a = strings.ReplaceAll(a, sc.Serial, "@DEVICE@")
		}
		a = strings.ReplaceAll(a, sc.StateDir, "@STATE@")
		for rec, ours := range step.Map {
			a = strings.ReplaceAll(a, ours, rec)
		}
		for _, tok := range []string{"<UDID>", "<EMU_SERIAL>", "<SERIAL>"} {
			a = strings.ReplaceAll(a, tok, "@DEVICE@")
		}
		a = normalizeStateToken(a)
		out[i] = a
	}
	return out
}

// recordedArgv 返回录制 argv 去掉 argv[0]（二进制路径）后的形状，state-dir
// 归一化为 @STATE@（录制 50d 的 state-ceiling 与其余录制的 state 同义）。
func recordedArgv(recordings, dir string) ([]string, error) {
	var argv []string
	b, err := os.ReadFile(filepath.Join(recordings, dir, "argv.json"))
	if err != nil {
		return nil, err
	}
	if json.Unmarshal(b, &argv) != nil || len(argv) == 0 {
		return nil, fmt.Errorf("bad argv.json in %s", dir)
	}
	out := make([]string, 0, len(argv)-1)
	for _, a := range argv[1:] {
		a = normalizeStateToken(a)
		for _, tok := range []string{"<UDID>", "<EMU_SERIAL>", "<SERIAL>"} {
			a = strings.ReplaceAll(a, tok, "@DEVICE@")
		}
		out = append(out, a)
	}
	return out, nil
}

func stepRecordings(sc scenario, step Step) string {
	if step.Recordings != "" {
		return step.Recordings
	}
	return sc.Recordings
}

func normalizeStateToken(a string) string {
	repls := []string{
		"<HOME>/.aru-agentdevice-probe/state-ceiling",
		"<HOME>/.aru-agentdevice-probe/state",
		"<HOME>/.aru-agentdevice-android-phone-probe/state",
		"<HOME>/.aru-agentdevice-android-probe/state",
		"<HOME>/.aru-agentdevice-pin-probe/emu/state",
		"<HOME>/.aru-agentdevice-pin-probe/ios/state",
	}
	for _, p := range repls {
		a = strings.ReplaceAll(a, p, "@STATE@")
	}
	return a
}

// Replay 对录制 stdout 做 session/路径替换；断言侧与假 CLI 共用同一份实现，
// 避免期望值与回放行为漂移。
func Replay(stdout []byte, step Step, subst map[string]string) []byte {
	for rec, ours := range step.Map {
		stdout = bytes.ReplaceAll(stdout, []byte(rec), []byte(ours))
	}
	for token, val := range subst {
		stdout = bytes.ReplaceAll(stdout, []byte(token), []byte(val))
	}
	return stdout
}

// ApplyFault 是录制的最小编辑派生故障：wrong-version 把 00-version 输出的
// 版本号改一位；not-json 换成非 JSON 字节；truncate 截断 JSON；owner-
// session-not-string 把 53 的 owner.session 值改成数字（归属不明形状）。
// device status 在 0.21.37 里只录到过成功形状，故障形状只能这样派生。
// 既被假 CLI 的 Step.Fault 消费，也被消费测试的 in-process execer 注入用。
func ApplyFault(stdout []byte, fault string) []byte {
	switch fault {
	case "wrong-version":
		return []byte("0.21.36\n")
	case "not-json":
		return []byte("not json")
	case "truncate":
		return stdout[:len(stdout)/2]
	case "owner-session-not-string":
		return bytes.ReplaceAll(stdout, []byte(`"session": "aru-probe-4"`), []byte(`"session": 123`))
	default:
		if fault != "" {
			fmt.Fprintf(os.Stderr, "fake CLI: unknown fault %q\n", fault)
		}
		return stdout
	}
}

// ExitErr 造一个携带指定退出码的真实 *exec.ExitError，供消费测试向适配器
// 的 execer 注入非零退出。
func ExitErr(code int) error {
	return exec.Command("sh", "-c", "exit "+strconv.Itoa(code)).Run()
}
