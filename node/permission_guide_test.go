package node

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

// agentDesktopPermissionTestdata 指向 PR #172 录制的 agent-desktop 1.0.2
// 真实输出；假上游输出逐字节取自录制文件，遇到录制 --help 中未列出的选项
// 直接失败。permissions_granted_derived.out 是派生形状（denied→granted、删
// suggestion），待新 Mac 走查时以节点子进程上下文的真实录制替换。
const agentDesktopPermissionTestdata = "../adapter/desktop/testdata/agent-desktop-1.0.2"

func permissionRecording(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(agentDesktopPermissionTestdata, name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func testDurationPtr(d time.Duration) *time.Duration { return &d }

// TestParsePermissionStatesAndReadiness 行为验收 1：判定只认
// data.<item>.state，顶层 ok:true 不被当作就绪；state 非 "granted"（denied/
// unknown/缺字段/未知值/缺项）一律未就绪。改坏 parsePermissionStates 或
// permissionReady（比如把 ok 当就绪、把 unknown 当就绪），本测试变红。
func TestParsePermissionStatesAndReadiness(t *testing.T) {
	denied := permissionRecording(t, "permissions_denied.out")
	granted := permissionRecording(t, "permissions_granted_derived.out")
	cases := []struct {
		name      string
		in        []byte
		want      map[string]string
		wantReady bool
	}{
		{
			name:      "recording denied: ok true does not imply ready",
			in:        denied,
			want:      map[string]string{"accessibility": "denied", "automation": "unknown", "screen_recording": "denied"},
			wantReady: false,
		},
		{
			name:      "derived granted shape is ready",
			in:        granted,
			want:      map[string]string{"accessibility": "granted", "automation": "unknown", "screen_recording": "granted"},
			wantReady: true,
		},
		{
			name:      "unknown state value is not ready",
			in:        []byte(`{"command":"permissions","data":{"accessibility":{"state":"weird"},"screen_recording":{"state":"granted"}},"ok":true}`),
			want:      map[string]string{"accessibility": "weird", "screen_recording": "granted"},
			wantReady: false,
		},
		{
			name:      "missing item is not ready",
			in:        []byte(`{"command":"permissions","data":{"screen_recording":{"state":"granted"}},"ok":true}`),
			want:      map[string]string{"screen_recording": "granted"},
			wantReady: false,
		},
		{
			name:      "missing state field is not ready",
			in:        []byte(`{"command":"permissions","data":{"accessibility":{"suggestion":"x"},"screen_recording":{"state":"granted"}},"ok":true}`),
			want:      map[string]string{"accessibility": "", "screen_recording": "granted"},
			wantReady: false,
		},
		{
			name:      "empty data is not ready",
			in:        []byte(`{"command":"permissions","data":{},"ok":true}`),
			want:      map[string]string{},
			wantReady: false,
		},
	}
	for _, tc := range cases {
		got := parsePermissionStates(tc.in)
		if got == nil {
			t.Fatalf("%s: parse returned nil", tc.name)
		}
		if !maps.Equal(got, tc.want) {
			t.Fatalf("%s: states = %v, want %v", tc.name, got, tc.want)
		}
		if ready := permissionReady(got); ready != tc.wantReady {
			t.Fatalf("%s: ready = %v, want %v", tc.name, ready, tc.wantReady)
		}
	}
	if got := parsePermissionStates([]byte("not json")); got != nil {
		t.Fatalf("garbage stdout parsed as %v, want nil", got)
	}
	if permissionReady(nil) {
		t.Fatal("nil states must not be ready")
	}
}

// TestShouldRunPermissionGuide 行为验收 3 的判定表：仅 darwin + 配置
// desktop_bin + 数据目录可用 + Aqua 会话才引导；会话探测失败按无法确认
// 处理。改坏任一条件（比如 ssh 会话也引导），本测试变红。
func TestShouldRunPermissionGuide(t *testing.T) {
	aqua := func() (sessionState, error) { return sessionState{ID: 1, Interactive: true}, nil }
	sshSession := func() (sessionState, error) { return sessionState{ID: 1, Interactive: false}, nil }
	broken := func() (sessionState, error) { return sessionState{}, errors.New("launchctl managername failed") }
	cases := []struct {
		name    string
		goos    string
		bin     string
		dataDir string
		session func() (sessionState, error)
		want    bool
	}{
		{"darwin aqua with bin", "darwin", "/opt/aru/agent-desktop", "/d", aqua, true},
		{"non-darwin never guides", "linux", "/opt/aru/agent-desktop", "/d", aqua, false},
		{"no desktop bin", "darwin", "", "/d", aqua, false},
		{"no data dir", "darwin", "/opt/aru/agent-desktop", "", aqua, false},
		{"non-aqua session", "darwin", "/opt/aru/agent-desktop", "/d", sshSession, false},
		{"session probe failure", "darwin", "/opt/aru/agent-desktop", "/d", broken, false},
	}
	for _, tc := range cases {
		if got := shouldRunPermissionGuide(tc.goos, tc.bin, tc.dataDir, tc.session); got != tc.want {
			t.Fatalf("%s: shouldRun = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// guideTestClock 是可注入时钟：sleep 推进假时钟，测试不靠真实时长。
type guideTestClock struct {
	now    time.Time
	sleeps []time.Duration
}

func newGuideTestClock() *guideTestClock {
	return &guideTestClock{now: time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)}
}

func (c *guideTestClock) nowFn() time.Time { return c.now }

func (c *guideTestClock) sleepFn(d time.Duration) {
	c.sleeps = append(c.sleeps, d)
	c.now = c.now.Add(d)
}

// TestRunPermissionGuideSequenceAndStateFile 行为验收 2：未就绪时依次
// permissions → permissions --request（一次）→ permissions --guide（一次）
// → 按间隔轮询 permissions，就绪即停；断言注入执行器收到的完整 argv 序列
// 与状态文件字节（0600、临时文件 + rename 原子写、无残留）。首次检测未就绪
// 时先落盘（requested=false）再发 --request，--request 的时刻被脚本捕获。
// 改坏序列（多弹一次、先弹后查、不轮询）或写文件非 0600，本测试变红。
func TestRunPermissionGuideSequenceAndStateFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, permissionStateFilename)
	deniedOut := permissionRecording(t, "permissions_denied.out")
	grantedOut := permissionRecording(t, "permissions_granted_derived.out")
	clock := newGuideTestClock()
	var calls [][]string
	var fileAtRequest []byte
	checks := 0
	run := func(argv []string) ([]byte, int, error) {
		calls = append(calls, argv)
		switch {
		case len(argv) == 1 && argv[0] == "permissions":
			check := checks
			checks++
			if check < 2 {
				return deniedOut, 0, nil
			}
			return grantedOut, 0, nil
		case len(argv) == 2 && argv[0] == "permissions" && argv[1] == "--request":
			fileAtRequest, _ = os.ReadFile(path)
			return nil, 0, nil
		case len(argv) == 2 && argv[0] == "permissions" && argv[1] == "--guide":
			return nil, 0, nil
		default:
			t.Fatalf("executor received argv outside the recorded shapes: %v", argv)
			return nil, 0, nil
		}
	}
	var logs []string
	runPermissionGuide(context.Background(), permissionGuideDeps{
		dataDir:  dir,
		run:      run,
		now:      clock.nowFn,
		sleep:    clock.sleepFn,
		interval: time.Second,
		deadline: 10 * time.Minute,
		log:      func(msg string) { logs = append(logs, msg) },
	})
	wantArgv := [][]string{
		{"permissions"},
		{"permissions", "--request"},
		{"permissions", "--guide"},
		{"permissions"},
		{"permissions"},
	}
	if !reflect.DeepEqual(calls, wantArgv) {
		t.Fatalf("argv sequence = %v, want %v", calls, wantArgv)
	}
	if !reflect.DeepEqual(clock.sleeps, []time.Duration{time.Second, time.Second}) {
		t.Fatalf("sleeps = %v, want two 1s intervals", clock.sleeps)
	}
	if !strings.Contains(strings.Join(logs, "\n"), "permission-ready") {
		t.Fatalf("logs missing permission-ready: %v", logs)
	}
	// 跨发布边界：--request 时刻的文件字节（首检先写、requested=false）。
	if string(fileAtRequest) != `{"items":{"accessibility":"denied","automation":"unknown","screen_recording":"denied"},"checked_at":"2026-11-16T12:00:00Z","requested":false,"guided":false,"ready":false}` {
		t.Fatalf("file at --request = %s", fileAtRequest)
	}
	final, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(final) != `{"items":{"accessibility":"granted","automation":"unknown","screen_recording":"granted"},"checked_at":"2026-11-16T12:00:02Z","requested":true,"guided":true,"ready":true}` {
		t.Fatalf("final file = %s", final)
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("state file perm = %v err = %v, want 0600", fi.Mode().Perm(), err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != permissionStateFilename {
		t.Fatalf("data dir entries = %v, want only permissions.json (no temp leftover)", entries)
	}
}

// TestRunPermissionGuideStopsAtDeadline 一直未就绪时按注入截止停止：恰好
// 一次 --request、一次 --guide（--request 失败不重试、不解析），之后只轮询
// 检测；文件停留在 ready=false。改坏截止（永不停）或重复弹窗，本测试变红。
func TestRunPermissionGuideStopsAtDeadline(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, permissionStateFilename)
	deniedOut := permissionRecording(t, "permissions_denied.out")
	clock := newGuideTestClock()
	var calls [][]string
	checks := 0
	run := func(argv []string) ([]byte, int, error) {
		calls = append(calls, argv)
		switch {
		case len(argv) == 1 && argv[0] == "permissions":
			checks++
			return deniedOut, 0, nil
		case len(argv) == 2 && argv[1] == "--request":
			return nil, 1, errors.New("exit status 1")
		case len(argv) == 2 && argv[1] == "--guide":
			return nil, 0, nil
		default:
			t.Fatalf("unexpected argv %v", argv)
			return nil, 0, nil
		}
	}
	var logs []string
	runPermissionGuide(context.Background(), permissionGuideDeps{
		dataDir:  dir,
		run:      run,
		now:      clock.nowFn,
		sleep:    clock.sleepFn,
		interval: time.Second,
		deadline: 3 * time.Second,
		log:      func(msg string) { logs = append(logs, msg) },
	})
	if checks != 4 || len(calls) != 6 {
		t.Fatalf("checks = %d total calls = %d, want 4 checks / 6 calls (check, request, guide, 3 polls)", checks, len(calls))
	}
	if !strings.Contains(strings.Join(logs, "\n"), "permission-guide-deadline") {
		t.Fatalf("logs missing deadline marker: %v", logs)
	}
	final, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(final) != `{"items":{"accessibility":"denied","automation":"unknown","screen_recording":"denied"},"checked_at":"2026-11-16T12:00:03Z","requested":true,"guided":true,"ready":false}` {
		t.Fatalf("final file = %s", final)
	}
}

// TestRunPermissionGuideAllGrantedSkipsRequest 启动即全部就绪：零弹窗，
// 只检测一次并写 ready 文件。
func TestRunPermissionGuideAllGrantedSkipsRequest(t *testing.T) {
	dir := t.TempDir()
	grantedOut := permissionRecording(t, "permissions_granted_derived.out")
	clock := newGuideTestClock()
	var calls [][]string
	run := func(argv []string) ([]byte, int, error) {
		calls = append(calls, argv)
		if len(argv) != 1 || argv[0] != "permissions" {
			t.Fatalf("expected only permissions check when already granted, got %v", argv)
		}
		return grantedOut, 0, nil
	}
	runPermissionGuide(context.Background(), permissionGuideDeps{
		dataDir: dir, run: run,
		now: clock.nowFn, sleep: clock.sleepFn,
		interval: time.Second, deadline: time.Minute,
		log: func(string) {},
	})
	if len(calls) != 1 {
		t.Fatalf("calls = %v, want a single check", calls)
	}
	final, err := os.ReadFile(filepath.Join(dir, permissionStateFilename))
	if err != nil {
		t.Fatal(err)
	}
	if string(final) != `{"items":{"accessibility":"granted","automation":"unknown","screen_recording":"granted"},"checked_at":"2026-11-16T12:00:00Z","requested":false,"guided":false,"ready":true}` {
		t.Fatalf("final file = %s", final)
	}
}

// TestRunPermissionGuideCheckFailureStops 检测执行失败或输出不可解析时停止
// 引导：不写文件、不再发起后续调用。吞错继续轮询会让假上游形状失检，本
// 测试变红。
func TestRunPermissionGuideCheckFailureStops(t *testing.T) {
	cases := []struct {
		name string
		out  []byte
		rc   int
		err  error
	}{
		{"exec error", nil, -1, errors.New("fork/exec failed")},
		{"unparseable stdout", []byte("oops"), 0, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			clock := newGuideTestClock()
			calls := 0
			run := func([]string) ([]byte, int, error) {
				calls++
				return tc.out, tc.rc, tc.err
			}
			runPermissionGuide(context.Background(), permissionGuideDeps{
				dataDir: dir, run: run,
				now: clock.nowFn, sleep: clock.sleepFn,
				interval: time.Second, deadline: time.Minute,
				log: func(string) {},
			})
			if calls != 1 {
				t.Fatalf("calls = %d, want exactly one failing check", calls)
			}
			if _, err := os.Stat(filepath.Join(dir, permissionStateFilename)); !os.IsNotExist(err) {
				t.Fatalf("state file written on check failure: %v", err)
			}
		})
	}
}

// TestExecPermissionCmdPassesOnlySubcommandArgv 穿过生产引导与执行器启动假
// agent-desktop 子进程，断言跨进程收到的 argv 字节逐行仅包含子命令参数，
// 且输出使用真实 permissions_denied.out 录制；未知参数由假上游非零拒绝。
// 若引导重复传入 bin、执行器改写参数或上游形状失配，实际 argv 文件断言变红。
func TestExecPermissionCmdPassesOnlySubcommandArgv(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake agent-desktop uses a POSIX shell script")
	}
	fixture := permissionRecording(t, "permissions_denied.out")
	fixturePath, err := filepath.Abs(filepath.Join(agentDesktopPermissionTestdata, "permissions_denied.out"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "agent-desktop")
	argvPath := filepath.Join(dir, "argv.txt")
	script := fmt.Sprintf(`#!/bin/sh
case "$#" in
1)
  [ "$1" = "permissions" ] || exit 64
  ;;
2)
  [ "$1" = "permissions" ] || exit 64
  case "$2" in --request|--guide) ;; *) exit 64 ;; esac
  ;;
*) exit 64 ;;
esac
printf '%%s\n' "$@" >> %q
cat %q
`, argvPath, fixturePath)
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(dir, "data")
	if err := os.Mkdir(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	now := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	runPermissionGuide(ctx, permissionGuideDeps{
		dataDir: dataDir,
		run: func(argv []string) ([]byte, int, error) {
			out, rc, err := execPermissionCmd(ctx, bin, argv)
			if err == nil && string(out) != string(fixture) {
				t.Fatalf("child stdout differs from recorded permission shape: got %q, want %q", out, fixture)
			}
			return out, rc, err
		},
		now:      func() time.Time { return now },
		sleep:    func(time.Duration) { t.Fatal("deadline should stop before polling") },
		interval: time.Second,
		deadline: 100 * time.Millisecond,
		log:      func(string) {},
	})
	gotArgv, err := os.ReadFile(argvPath)
	if err != nil {
		t.Fatal(err)
	}
	wantArgv := "permissions\npermissions\n--request\npermissions\n--guide\n"
	if string(gotArgv) != wantArgv {
		t.Fatalf("child argv bytes = %q, want %q", gotArgv, wantArgv)
	}
	out, rc, err := execPermissionCmd(ctx, bin, []string{"permissions", "--unrecorded"})
	if err == nil || rc != 64 || len(out) != 0 {
		t.Fatalf("unrecorded option rc=%d err=%v stdout=%q, want exit 64 and no output", rc, err, out)
	}
	gotArgv, err = os.ReadFile(argvPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotArgv) != wantArgv {
		t.Fatalf("fake upstream recorded an undeclared option: %q", gotArgv)
	}
}

// TestNodeLinuxMountWritesNothing 锁挂载点：linux（CI 平台）下即使配置了
// desktop_bin，节点也不产生任何状态文件——引导决策只在 darwin 生效。
func TestNodeLinuxMountWritesNothing(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("darwin 会走真实会话探测，挂载点无副作用只在 CI linux 上断言")
	}
	dir := t.TempDir()
	n, err := New(Config{
		GatewayURL: "https://gw.example:8443", Token: "t", Device: "m2c",
		DataDir: dir, DesktopBin: filepath.Join(dir, "agent-desktop"),
	})
	if err != nil {
		t.Fatal(err)
	}
	n.maybeStartPermissionGuide(context.Background())
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("linux node wrote entries: %v", entries)
	}
}

// waitTestClock 是 join 授权等待的可注入时钟：sleep 推进假时钟。
type waitTestClock struct{ now time.Time }

func (c *waitTestClock) nowFn() time.Time { return c.now }

func (c *waitTestClock) sleepFn(d time.Duration) { c.now = c.now.Add(d) }

func newWaitTestClock() *waitTestClock {
	return &waitTestClock{now: time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)}
}

// TestWaitDesktopPermissionsReadyFromStateFile 行为验收 4（全部已授权）：
// 真实读盘，首读即 ready → 打印等待头、逐项进度与就绪行后立即返回，不进
// 入轮询。改坏渲染或 ready 判定，本测试变红。
func TestWaitDesktopPermissionsReadyFromStateFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, permissionStateFilename)
	raw := []byte(`{"items":{"accessibility":"granted","automation":"unknown","screen_recording":"granted"},"checked_at":"2026-11-16T12:00:00Z","requested":true,"guided":true,"ready":true}`)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	clock := newWaitTestClock()
	waitDesktopPermissions(permissionWaitDeps{
		out: &out, dataDir: dir, goos: "darwin", desktop: true,
		wait: testDurationPtr(5 * time.Minute), interval: time.Second,
		now:   clock.nowFn,
		sleep: func(time.Duration) { t.Fatal("must not poll when ready on first read") },
	})
	want := "等待桌面授权（最长 5m0s；就绪后自动继续）……\n" +
		"桌面授权进度：\n" +
		"  accessibility: granted（已授权）\n" +
		"  screen_recording: granted（已授权）\n" +
		"  automation: unknown（仅展示，不阻塞）\n" +
		"桌面授权已全部就绪。\n"
	if out.String() != want {
		t.Fatalf("output =\n%s\nwant:\n%s", out.String(), want)
	}
}

// TestWaitDesktopPermissionsShowsProgressThenReady 行为验收 4（等待中逐项
// 变化）：文件从 denied 变 granted 时重印进度块并立即返回；状态不变不重印。
// 改坏「变化才重印」或就绪即停，本测试变红。
func TestWaitDesktopPermissionsShowsProgressThenReady(t *testing.T) {
	deniedRaw := []byte(`{"items":{"accessibility":"denied","automation":"unknown","screen_recording":"denied"},"checked_at":"2026-11-16T12:00:00Z","requested":true,"guided":true,"ready":false}`)
	grantedRaw := []byte(`{"items":{"accessibility":"granted","automation":"unknown","screen_recording":"granted"},"checked_at":"2026-11-16T12:00:01Z","requested":true,"guided":true,"ready":true}`)
	reads := 0
	read := func(string) ([]byte, error) {
		reads++
		if reads == 1 {
			return deniedRaw, nil
		}
		return grantedRaw, nil
	}
	var out strings.Builder
	clock := newWaitTestClock()
	var sleeps []time.Duration
	waitDesktopPermissions(permissionWaitDeps{
		out: &out, dataDir: t.TempDir(), goos: "darwin", desktop: true,
		wait: testDurationPtr(5 * time.Minute), interval: time.Second,
		now:   clock.nowFn,
		sleep: func(d time.Duration) { sleeps = append(sleeps, d); clock.sleepFn(d) },
		read:  read,
	})
	want := "等待桌面授权（最长 5m0s；就绪后自动继续）……\n" +
		"桌面授权进度：\n" +
		"  accessibility: denied（待授权）\n" +
		"  screen_recording: denied（待授权）\n" +
		"  automation: unknown（仅展示，不阻塞）\n" +
		"桌面授权进度：\n" +
		"  accessibility: granted（已授权）\n" +
		"  screen_recording: granted（已授权）\n" +
		"  automation: unknown（仅展示，不阻塞）\n" +
		"桌面授权已全部就绪。\n"
	if out.String() != want {
		t.Fatalf("output =\n%s\nwant:\n%s", out.String(), want)
	}
	if !reflect.DeepEqual(sleeps, []time.Duration{time.Second}) {
		t.Fatalf("sleeps = %v, want one 1s interval", sleeps)
	}
}

// TestWaitDesktopPermissionsDeadlineHintsDoctor 行为验收 4（超时）：文件
// 一直不出现（前两次 not-exist 按未写处理，不算读取失败）与一直未就绪都不
// 报错；截止后提示 aru node doctor 并正常返回。nil wait 取默认 10 分钟。
// 改坏截止提示或把等待当失败，本测试变红。
func TestWaitDesktopPermissionsDeadlineHintsDoctor(t *testing.T) {
	deniedRaw := []byte(`{"items":{"accessibility":"denied","automation":"unknown","screen_recording":"denied"},"checked_at":"2026-11-16T12:00:00Z","requested":true,"guided":true,"ready":false}`)
	reads := 0
	read := func(string) ([]byte, error) {
		reads++
		if reads <= 2 {
			return nil, os.ErrNotExist
		}
		return deniedRaw, nil
	}
	var out strings.Builder
	clock := newWaitTestClock()
	waitDesktopPermissions(permissionWaitDeps{
		out: &out, dataDir: t.TempDir(), goos: "darwin", desktop: true,
		wait: nil, interval: time.Second,
		now: clock.nowFn, sleep: clock.sleepFn, read: read,
	})
	got := out.String()
	if !strings.Contains(got, "等待桌面授权（最长 10m0s") {
		t.Fatalf("output missing default 10m header:\n%s", got)
	}
	if strings.Count(got, "桌面授权进度：") != 1 {
		t.Fatalf("progress block must print exactly once (unchanged states not reprinted):\n%s", got)
	}
	if !strings.Contains(got, "aru node doctor") || !strings.Contains(got, "桌面授权等待截止") {
		t.Fatalf("output missing deadline + doctor hint:\n%s", got)
	}
	if reads != 601 {
		t.Fatalf("reads = %d, want 601 (t=0..600, deadline 10m at 1s interval)", reads)
	}
}

// TestWaitDesktopPermissionsCorruptFileStops 文件存在但损坏时状态不可信：
// 打印原因后不再等待，不把损坏当未就绪空轮到截止。
func TestWaitDesktopPermissionsCorruptFileStops(t *testing.T) {
	var out strings.Builder
	clock := newWaitTestClock()
	reads := 0
	waitDesktopPermissions(permissionWaitDeps{
		out: &out, dataDir: t.TempDir(), goos: "darwin", desktop: true,
		wait: testDurationPtr(time.Minute), interval: time.Second,
		now:   clock.nowFn,
		sleep: func(time.Duration) { t.Fatal("must not poll after a corrupt state file") },
		read:  func(string) ([]byte, error) { reads++; return []byte("nope"), nil },
	})
	if reads != 1 {
		t.Fatalf("reads = %d, want 1", reads)
	}
	if !strings.Contains(out.String(), "解析") || !strings.Contains(out.String(), "aru node doctor") {
		t.Fatalf("output missing parse failure + doctor hint:\n%s", out.String())
	}
}

// TestWaitDesktopPermissionsSkips 行为验收 4（不等待）与门条件表：wait=0、
// 非 darwin、未申报 desktop、--no-service、无输出端——任一命中即零读取、
// 零输出。改坏门条件（比如 linux 也等），本测试变红。
func TestWaitDesktopPermissionsSkips(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*permissionWaitDeps)
	}{
		{"wait zero disables", func(d *permissionWaitDeps) { d.wait = testDurationPtr(0) }},
		{"non-darwin skips", func(d *permissionWaitDeps) { d.goos = "linux" }},
		{"desktop not offered skips", func(d *permissionWaitDeps) { d.desktop = false }},
		{"no-service skips", func(d *permissionWaitDeps) { d.nosvc = true }},
		{"nil writer skips", func(d *permissionWaitDeps) { d.out = nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out strings.Builder
			clock := newWaitTestClock()
			reads := 0
			deps := permissionWaitDeps{
				out: &out, dataDir: t.TempDir(), goos: "darwin", desktop: true,
				wait: testDurationPtr(time.Minute), interval: time.Second,
				now: clock.nowFn, sleep: clock.sleepFn,
				read: func(string) ([]byte, error) { reads++; return nil, nil },
			}
			tc.mut(&deps)
			waitDesktopPermissions(deps)
			if reads != 0 || out.Len() != 0 {
				t.Fatalf("reads = %d output = %q, want zero reads and no output", reads, out.String())
			}
		})
	}
}
