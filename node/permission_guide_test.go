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

// agentDesktopPermissionTestdata 指向 agent-desktop 1.0.2 的真实录制；假上游
// 输出逐字节取自录制文件，遇到录制 --help 中未列出的选项直接失败。已授权
// 形状来自节点子进程上下文的真实录制。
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
	granted := permissionRecording(t, "permissions_granted.out")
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
// permissions → permissions --request（一次）→ 对未授予必授权项各打开一次
// 设置页（不再有 --guide）→ 轮询至就绪；断言注入执行器收到的完整 argv 序列、
// open runner 收到的完整 open argv 与状态文件字节（0600、原子写、无残留）。
// 首检未就绪时先落盘（requested=false）再发 --request，时刻被脚本捕获。
// 改坏序列、复活 --guide、open 多打或写文件非 0600，本测试变红。
func TestRunPermissionGuideSequenceAndStateFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, permissionStateFilename)
	deniedOut := permissionRecording(t, "permissions_denied.out")
	grantedOut := permissionRecording(t, "permissions_granted.out")
	clock := newGuideTestClock()
	var calls [][]string
	var opens [][]string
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
		default:
			t.Fatalf("executor received argv outside the recorded shapes: %v", argv)
			return nil, 0, nil
		}
	}
	var logs []string
	runPermissionGuide(context.Background(), permissionGuideDeps{
		dataDir: dir,
		run:     run,
		open: func(argv []string) (int, error) {
			opens = append(opens, argv)
			return 0, nil
		},
		executable: func() (string, error) { return "/opt/aru/bin/aru", nil },
		now:        clock.nowFn,
		sleep:      clock.sleepFn,
		interval:   time.Second,
		deadline:   10 * time.Minute,
		log:        func(msg string) { logs = append(logs, msg) },
	})
	wantArgv := [][]string{
		{"permissions"},
		{"permissions", "--request"},
		{"permissions"},
		{"permissions"},
	}
	if !reflect.DeepEqual(calls, wantArgv) {
		t.Fatalf("argv sequence = %v, want %v", calls, wantArgv)
	}
	wantOpens := [][]string{
		{openSettingsBin, "x-apple.systempreferences:com.apple.preference.security?Privacy_Accessibility"},
		{openSettingsBin, "x-apple.systempreferences:com.apple.preference.security?Privacy_ScreenCapture"},
	}
	if !reflect.DeepEqual(opens, wantOpens) {
		t.Fatalf("opens = %v, want each ungranted item's settings page exactly once", opens)
	}
	if !reflect.DeepEqual(clock.sleeps, []time.Duration{time.Second, time.Second}) {
		t.Fatalf("sleeps = %v, want two 1s intervals", clock.sleeps)
	}
	if !strings.Contains(strings.Join(logs, "\n"), "permission-ready") {
		t.Fatalf("logs missing permission-ready: %v", logs)
	}
	// 跨发布边界：--request 时刻的文件字节（首检先写、requested=false、
	// grant_target 为注入的节点本体路径）。
	if string(fileAtRequest) != `{"items":{"accessibility":"denied","automation":"unknown","screen_recording":"denied"},"checked_at":"2026-11-16T12:00:00Z","requested":false,"guided":false,"grant_target":"/opt/aru/bin/aru","ready":false}` {
		t.Fatalf("file at --request = %s", fileAtRequest)
	}
	final, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(final) != `{"items":{"accessibility":"granted","automation":"unknown","screen_recording":"granted"},"checked_at":"2026-11-16T12:00:02Z","requested":true,"guided":true,"grant_target":"/opt/aru/bin/aru","ready":true}` {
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
// 一次 --request、一轮 open（轮询不重复打开），之后只轮询检测；文件停留在
// ready=false。改坏截止或重复弹窗/重复打开，本测试变红。
func TestRunPermissionGuideStopsAtDeadline(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, permissionStateFilename)
	deniedOut := permissionRecording(t, "permissions_denied.out")
	clock := newGuideTestClock()
	var calls [][]string
	var opens [][]string
	checks := 0
	run := func(argv []string) ([]byte, int, error) {
		calls = append(calls, argv)
		switch {
		case len(argv) == 1 && argv[0] == "permissions":
			checks++
			return deniedOut, 0, nil
		case len(argv) == 2 && argv[1] == "--request":
			return nil, 1, errors.New("exit status 1")
		default:
			t.Fatalf("unexpected argv %v", argv)
			return nil, 0, nil
		}
	}
	var logs []string
	runPermissionGuide(context.Background(), permissionGuideDeps{
		dataDir: dir,
		run:     run,
		open: func(argv []string) (int, error) {
			opens = append(opens, argv)
			return 0, nil
		},
		executable: func() (string, error) { return "/opt/aru/bin/aru", nil },
		now:        clock.nowFn,
		sleep:      clock.sleepFn,
		interval:   time.Second,
		deadline:   3 * time.Second,
		log:        func(msg string) { logs = append(logs, msg) },
	})
	if checks != 4 || len(calls) != 5 {
		t.Fatalf("checks = %d total calls = %d, want 4 checks / 5 calls (check, request, 3 polls)", checks, len(calls))
	}
	if len(opens) != 2 {
		t.Fatalf("opens = %v, want exactly two (one per ungranted item, no repeats across polls)", opens)
	}
	if !strings.Contains(strings.Join(logs, "\n"), "permission-guide-deadline") {
		t.Fatalf("logs missing deadline marker: %v", logs)
	}
	final, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(final) != `{"items":{"accessibility":"denied","automation":"unknown","screen_recording":"denied"},"checked_at":"2026-11-16T12:00:03Z","requested":true,"guided":true,"grant_target":"/opt/aru/bin/aru","ready":false}` {
		t.Fatalf("final file = %s", final)
	}
}

// TestRunPermissionGuideAllGrantedSkipsRequest 启动即全部就绪：零弹窗，
// 只检测一次并写 ready 文件。
func TestRunPermissionGuideAllGrantedSkipsRequest(t *testing.T) {
	dir := t.TempDir()
	grantedOut := permissionRecording(t, "permissions_granted.out")
	clock := newGuideTestClock()
	var calls [][]string
	opens := 0
	run := func(argv []string) ([]byte, int, error) {
		calls = append(calls, argv)
		if len(argv) != 1 || argv[0] != "permissions" {
			t.Fatalf("expected only permissions check when already granted, got %v", argv)
		}
		return grantedOut, 0, nil
	}
	runPermissionGuide(context.Background(), permissionGuideDeps{
		dataDir: dir, run: run,
		open:       func([]string) (int, error) { opens++; return 0, nil },
		executable: func() (string, error) { return "/opt/aru/bin/aru", nil },
		now:        clock.nowFn, sleep: clock.sleepFn,
		interval: time.Second, deadline: time.Minute,
		log: func(string) {},
	})
	if len(calls) != 1 || opens != 0 {
		t.Fatalf("calls = %v opens = %d, want a single check and no settings page", calls, opens)
	}
	final, err := os.ReadFile(filepath.Join(dir, permissionStateFilename))
	if err != nil {
		t.Fatal(err)
	}
	if string(final) != `{"items":{"accessibility":"granted","automation":"unknown","screen_recording":"granted"},"checked_at":"2026-11-16T12:00:00Z","requested":false,"guided":false,"grant_target":"/opt/aru/bin/aru","ready":true}` {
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
				open:       func([]string) (int, error) { t.Fatal("no settings page after a failed check"); return 0, nil },
				executable: func() (string, error) { return "/opt/aru/bin/aru", nil },
				now:        clock.nowFn, sleep: clock.sleepFn,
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
// agent-desktop 子进程，断言跨进程收到的 argv 字节逐行仅包含子命令参数
// （不再含 --guide；假上游对未知参数非零拒绝），且输出使用真实
// permissions_denied.out 录制。若引导重复传入 bin、执行器改写参数、复活
// --guide 或上游形状失配，实际 argv 文件断言变红。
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
  [ "$2" = "--request" ] || exit 64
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
		open:       func([]string) (int, error) { return 0, nil },
		executable: func() (string, error) { return "/opt/aru/bin/aru", nil },
		now:        func() time.Time { return now },
		sleep:      func(time.Duration) { t.Fatal("deadline should stop before polling") },
		interval:   time.Second,
		deadline:   100 * time.Millisecond,
		log:        func(string) {},
	})
	gotArgv, err := os.ReadFile(argvPath)
	if err != nil {
		t.Fatal(err)
	}
	wantArgv := "permissions\npermissions\n--request\n"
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

// TestRunPermissionGuideOpensOnlyUngrantedItems（#237）：已授予的必授权项
// 不打开设置页，未授予项恰好一次。已授予项也弹页本测试变红。
func TestRunPermissionGuideOpensOnlyUngrantedItems(t *testing.T) {
	dir := t.TempDir()
	mixedOut := []byte(`{"command":"permissions","data":{"accessibility":{"state":"granted"},"screen_recording":{"state":"denied"}},"ok":true}`)
	grantedOut := permissionRecording(t, "permissions_granted.out")
	clock := newGuideTestClock()
	var opens [][]string
	checks := 0
	runPermissionGuide(context.Background(), permissionGuideDeps{
		dataDir: dir,
		run: func(argv []string) ([]byte, int, error) {
			checks++
			if checks == 1 {
				return mixedOut, 0, nil
			}
			return grantedOut, 0, nil
		},
		open: func(argv []string) (int, error) {
			opens = append(opens, argv)
			return 0, nil
		},
		executable: func() (string, error) { return "/opt/aru/bin/aru", nil },
		now:        clock.nowFn, sleep: clock.sleepFn,
		interval: time.Second, deadline: time.Minute,
		log: func(string) {},
	})
	want := [][]string{{openSettingsBin, "x-apple.systempreferences:com.apple.preference.security?Privacy_ScreenCapture"}}
	if !reflect.DeepEqual(opens, want) {
		t.Fatalf("opens = %v, want exactly the screen_recording settings page once", opens)
	}
}

// TestRunPermissionGuideExecutableUnresolvedStops（#237）：节点本体路径解析
// 失败时 fail fast：记 permission-guide-executable-unresolved，零调用、不写
// 文件。吞错继续引导会让 grant_target 落空串，本测试变红。
func TestRunPermissionGuideExecutableUnresolvedStops(t *testing.T) {
	dir := t.TempDir()
	clock := newGuideTestClock()
	runCalls, openCalls := 0, 0
	var logs []string
	runPermissionGuide(context.Background(), permissionGuideDeps{
		dataDir:    dir,
		run:        func([]string) ([]byte, int, error) { runCalls++; return nil, 0, nil },
		open:       func([]string) (int, error) { openCalls++; return 0, nil },
		executable: func() (string, error) { return "", errors.New("executable path unavailable") },
		now:        clock.nowFn, sleep: clock.sleepFn,
		interval: time.Second, deadline: time.Minute,
		log: func(msg string) { logs = append(logs, msg) },
	})
	if runCalls != 0 || openCalls != 0 {
		t.Fatalf("run = %d open = %d, want none after unresolved executable", runCalls, openCalls)
	}
	if !strings.Contains(strings.Join(logs, "\n"), "permission-guide-executable-unresolved") {
		t.Fatalf("logs missing unresolved marker: %v", logs)
	}
	if _, err := os.Stat(filepath.Join(dir, permissionStateFilename)); !os.IsNotExist(err) {
		t.Fatalf("state file written on unresolved executable: %v", err)
	}
}

// TestExecOpenCmdExecutesArgvVerbatim 生产 open 执行器边界：argv 原样 exec，
// 成功 rc=0 err=nil，上游非零退出码透传且 err 非空。改坏 argv 拼装或退出码
// 透传，本测试变红。
func TestExecOpenCmdExecutesArgvVerbatim(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake open uses a POSIX shell script")
	}
	dir := t.TempDir()
	argvLog := filepath.Join(dir, "open-argv.log")
	script := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$@" >> %q
[ "$1" = "good" ] && exit 0
exit 3
`, argvLog)
	fake := filepath.Join(dir, "open")
	if err := os.WriteFile(fake, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	rc, err := execOpenCmd(ctx, []string{fake, "good"})
	if rc != 0 || err != nil {
		t.Fatalf("good rc = %d err = %v, want 0 and nil", rc, err)
	}
	rc, err = execOpenCmd(ctx, []string{fake, "bad"})
	if rc != 3 || err == nil {
		t.Fatalf("bad rc = %d err = %v, want 3 and non-nil", rc, err)
	}
	got, err := os.ReadFile(argvLog)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "good\nbad\n" {
		t.Fatalf("open argv bytes = %q, want %q", got, "good\nbad\n")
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
	raw := []byte(`{"items":{"accessibility":"granted","automation":"unknown","screen_recording":"granted"},"checked_at":"2026-11-16T12:00:00Z","requested":true,"guided":true,"grant_target":"/opt/aru/bin/aru","ready":true}`)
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

// TestWaitDesktopPermissionsShowsProgressThenReady 行为验收 4：denied 变
// granted 时重印进度块并就绪即返；状态不变不重印；待授权且有 grant_target
// 时进度块带授权对象提示行（#237），就绪后无。改坏任一态，本测试变红。
func TestWaitDesktopPermissionsShowsProgressThenReady(t *testing.T) {
	deniedRaw := []byte(`{"items":{"accessibility":"denied","automation":"unknown","screen_recording":"denied"},"checked_at":"2026-11-16T12:00:00Z","requested":true,"guided":true,"grant_target":"/opt/aru/bin/aru","ready":false}`)
	grantedRaw := []byte(`{"items":{"accessibility":"granted","automation":"unknown","screen_recording":"granted"},"checked_at":"2026-11-16T12:00:01Z","requested":true,"guided":true,"grant_target":"/opt/aru/bin/aru","ready":true}`)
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
		"请在「系统设置 → 隐私与安全性」的对应列表中打开 /opt/aru/bin/aru（授权对象是 aru，不是 agent-desktop）\n" +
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
	// grant_target 为空（旧文件）时不出现授权对象提示行。
	if strings.Contains(got, "请在「系统设置") {
		t.Fatalf("output must not name a grant target when grant_target is empty:\n%s", got)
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
