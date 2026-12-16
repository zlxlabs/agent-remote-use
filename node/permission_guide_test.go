package node

import (
	"context"
	"encoding/json"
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

	"github.com/zlxlabs/agent-remote-use/proto"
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

// TestRunPermissionGuideSequenceAndStateFile 锁纯观察时序：启动立即检测，
// 后续检测到 ready 仍继续复查；只有读权限状态与写 permissions.json，不触发
// request/open。改坏纯观察边界或原子文件权限，本测试变红。
func TestRunPermissionGuideSequenceAndStateFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, permissionStateFilename)
	deniedOut := permissionRecording(t, "permissions_denied.out")
	grantedOut := permissionRecording(t, "permissions_granted.out")
	clock := newGuideTestClock()
	var calls [][]string
	var opens [][]string
	checks := 0
	run := func(argv []string) ([]byte, int, error) {
		calls = append(calls, argv)
		switch {
		case len(argv) == 1 && argv[0] == "permissions":
			check := checks
			checks++
			if check < 1 {
				return deniedOut, 0, nil
			}
			return grantedOut, 0, nil
		default:
			t.Fatalf("executor received argv outside the recorded shapes: %v", argv)
			return nil, 0, nil
		}
	}
	var logs []string
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	runPermissionGuide(ctx, permissionGuideDeps{
		dataDir: dir,
		run:     run,
		open: func(argv []string) (int, error) {
			opens = append(opens, argv)
			return 0, nil
		},
		executable: func() (string, error) { return "/opt/aru/bin/aru", nil },
		now:        clock.nowFn,
		sleep: func(d time.Duration) {
			clock.sleepFn(d)
			if len(clock.sleeps) == 2 {
				cancel()
			}
		},
		log: func(msg string) { logs = append(logs, msg) },
	})
	wantArgv := [][]string{{"permissions"}, {"permissions"}}
	if !reflect.DeepEqual(calls, wantArgv) {
		t.Fatalf("argv sequence = %v, want %v", calls, wantArgv)
	}
	if len(opens) != 0 {
		t.Fatalf("observation opened settings pages: %v", opens)
	}
	if !reflect.DeepEqual(clock.sleeps, []time.Duration{2 * time.Second, 30 * time.Second}) {
		t.Fatalf("sleeps = %v, want 2s while unready then 30s when ready", clock.sleeps)
	}
	if !strings.Contains(strings.Join(logs, "\n"), "permission-ready") {
		t.Fatalf("logs missing permission-ready: %v", logs)
	}
	final, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(final) != `{"items":{"accessibility":"granted","automation":"unknown","screen_recording":"granted"},"started_at":"0001-01-01T00:00:00Z","checked_at":"2026-11-16T12:00:02Z","requested":false,"guided":false,"grant_target":"/opt/aru/bin/aru","ready":true}` {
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

// TestRunPermissionGuideCheckFailureContinues 锁定失败落盘并等待下一周期。
func TestRunPermissionGuideCheckFailureContinues(t *testing.T) {
	cases := []struct {
		name string
		out  []byte
		rc   int
		err  error
	}{
		{"exec error", nil, -1, errors.New("fork/exec failed")},
		{"nonzero rc", nil, 7, nil},
		{"unparseable stdout", []byte("oops"), 0, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			clock := newGuideTestClock()
			if err := writePermissionFile(filepath.Join(dir, permissionStateFilename), permissionFile{
				Items: map[string]string{"accessibility": "granted", "screen_recording": "granted"}, Ready: true,
			}); err != nil {
				t.Fatal(err)
			}
			calls := 0
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var logs []string
			run := func([]string) ([]byte, int, error) {
				calls++
				return tc.out, tc.rc, tc.err
			}
			runPermissionGuide(ctx, permissionGuideDeps{
				dataDir: dir, run: run,
				open:       func([]string) (int, error) { t.Fatal("no settings page after a failed check"); return 0, nil },
				executable: func() (string, error) { return "/opt/aru/bin/aru", nil },
				now:        clock.nowFn, sleep: func(d time.Duration) {
					if d != permissionGuidePollInterval {
						t.Fatalf("failure interval = %v", d)
					}
					cancel()
				},
				log: func(s string) { logs = append(logs, s) },
			})
			if calls != 1 {
				t.Fatalf("calls = %d, want exactly one failing check", calls)
			}
			if !strings.Contains(strings.Join(logs, "\n"), "permission-observation-failed") {
				t.Fatalf("logs = %v, want permission-observation-failed", logs)
			}
			state, err := ReadPermissionStateFile(dir)
			if err != nil {
				t.Fatal(err)
			}
			if state.Ready || state.Error == "" {
				t.Fatalf("failed check state = %+v, want error and ready=false", state)
			}
			if tc.err != nil {
				msg := newDesktopProbeNode(t, dir).statusMessage()
				if !strings.Contains(msg.Reason, tc.err.Error()) {
					t.Fatalf("device reason = %q, want execution error %q", msg.Reason, tc.err)
				}
			}
			written, err := os.ReadFile(filepath.Join(dir, permissionStateFilename))
			if err != nil || !strings.Contains(string(written), `"error":`) || strings.Contains(string(written), `"ready":true`) {
				t.Fatalf("failed state bytes = %s err=%v, want error and ready=false", written, err)
			}
		})
	}
}

func TestPermissionObservationFailureAndRecovery(t *testing.T) {
	for _, tc := range []struct {
		name, first, last string
		initialReady      bool
	}{
		{"revoked", "permissions_granted.out", "permissions_denied.out", true},
		{"granted", "permissions_denied.out", "permissions_granted.out", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			n := newDesktopProbeNode(t, dir)
			first, last := permissionRecording(t, tc.first), permissionRecording(t, tc.last)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			checks, requests, steps, opens := 0, 0, 0, 0
			clock := newGuideTestClock()
			deps := permissionGuideDeps{
				dataDir: dir,
				run: func(argv []string) ([]byte, int, error) {
					if len(argv) == 2 && argv[0] == "permissions" && argv[1] == "--request" {
						requests++
						return nil, 0, nil
					}
					if len(argv) != 1 || argv[0] != "permissions" {
						t.Fatalf("unexpected request: %v", argv)
					}
					checks++
					switch checks {
					case 1:
						return first, 0, nil
					case 2:
						return nil, 7, nil
					default:
						return last, 0, nil
					}
				},
				executable:  func() (string, error) { return "/opt/aru/bin/aru", nil },
				fingerprint: func(string) (string, error) { return "fingerprint", nil },
				open:        func([]string) (int, error) { opens++; return 0, nil },
				now:         clock.nowFn,
				sleep: func(interval time.Duration) {
					steps++
					msg := n.statusMessage()
					if steps == 1 && (msg.Status == "online") != tc.initialReady {
						t.Fatalf("initial status = %+v", msg)
					}
					if steps == 2 && (msg.Status != "permission_missing" || !strings.Contains(msg.Reason, "observation")) {
						t.Fatalf("failed observation status = %+v", msg)
					}
					if steps == 2 && interval != permissionGuidePollInterval {
						t.Fatalf("failure interval = %v", interval)
					}
					if steps == 3 {
						if (msg.Status == "online") == tc.initialReady {
							t.Fatalf("recovered status = %+v", msg)
						}
						cancel()
					}
				},
				log: func(string) {},
			}
			wantRequests := 0
			if !tc.initialReady {
				runPermissionRequest(ctx, deps)
				checks = 0
				wantRequests = 1
			}
			runPermissionGuide(ctx, deps)
			if checks != 3 || steps != 3 || requests != wantRequests || opens != wantRequests {
				t.Fatalf("checks=%d steps=%d requests=%d opens=%d, want 3, 3, %d, %d", checks, steps, requests, opens, wantRequests, wantRequests)
			}
		})
	}
}

// TestExecPermissionCmdPassesOnlySubcommandArgv 锁定真实子进程 argv 与录制输出。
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
	runPermissionRequest(ctx, permissionGuideDeps{
		dataDir: dataDir,
		run: func(argv []string) ([]byte, int, error) {
			out, rc, err := execPermissionCmd(ctx, bin, argv)
			if err == nil && string(out) != string(fixture) {
				t.Fatalf("child stdout differs from recorded permission shape: got %q, want %q", out, fixture)
			}
			return out, rc, err
		},
		open:        func([]string) (int, error) { return 0, nil },
		executable:  func() (string, error) { return "/opt/aru/bin/aru", nil },
		fingerprint: func(string) (string, error) { return "size=10;mtime=20", nil },
		now:         func() time.Time { return now },
		log:         func(string) {},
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

// TestRunPermissionGuideOpensOnlyUngrantedItems 锁定只打开未授予项页面。
func TestRunPermissionGuideOpensOnlyUngrantedItems(t *testing.T) {
	dir := t.TempDir()
	mixedOut := []byte(`{"command":"permissions","data":{"accessibility":{"state":"granted"},"screen_recording":{"state":"denied"}},"ok":true}`)
	grantedOut := permissionRecording(t, "permissions_granted.out")
	clock := newGuideTestClock()
	var opens [][]string
	checks := 0
	runPermissionRequest(context.Background(), permissionGuideDeps{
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
		executable:  func() (string, error) { return "/opt/aru/bin/aru", nil },
		fingerprint: func(string) (string, error) { return "size=10;mtime=20", nil },
		now:         clock.nowFn,
		log:         func(string) {},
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

func TestWaitDesktopPermissionsIgnoresPreviousProcess(t *testing.T) {
	for _, tc := range []struct{ name, stale string }{
		{"ready", `{"started_at":"2026-11-16T11:59:00Z","ready":true}`},
		{"error", `{"started_at":"2026-11-16T11:59:00Z","error":"old error"}`},
		{"missing", `{"ready":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, permissionStateFilename)
			var stale map[string]any
			if err := json.Unmarshal([]byte(tc.stale), &stale); err != nil {
				t.Fatal(err)
			}
			stale["requested_for"] = []map[string]string{{"grant_target": "/aru", "fingerprint": "same"}}
			raw, err := json.Marshal(stale)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			clock := newWaitTestClock()
			var out strings.Builder
			polls := 0
			waitDesktopPermissions(permissionWaitDeps{
				out: &out, dataDir: dir, goos: "darwin", desktop: true,
				wait: testDurationPtr(time.Minute), interval: time.Second, now: clock.nowFn, startedAt: clock.now,
				sleep: func(d time.Duration) {
					polls++
					if strings.Contains(out.String(), "桌面授权进度") || strings.Contains(out.String(), "old error") {
						t.Fatalf("stale output: %s", out.String())
					}
					deps := permissionGuideDeps{startedAt: clock.now, now: clock.nowFn, run: func([]string) ([]byte, int, error) {
						if tc.name == "error" {
							return nil, 7, nil
						}
						return permissionRecording(t, "permissions_granted.out"), 0, nil
					}}
					for i := 0; i < 2; i++ {
						_, err := refreshPermissionState(deps, path, "/aru")
						if err != nil && !(tc.name == "error" && errors.Is(err, errPermissionObservation)) {
							t.Fatal(err)
						}
						b, err := os.ReadFile(path)
						if err != nil {
							t.Fatal(err)
						}
						var written struct {
							StartedAt    time.Time               `json:"started_at"`
							RequestedFor []permissionRequestMark `json:"requested_for"`
						}
						if err := json.Unmarshal(b, &written); err != nil {
							t.Fatal(err)
						}
						if !written.StartedAt.Equal(deps.startedAt) || len(written.RequestedFor) != 1 || written.RequestedFor[0].Fingerprint != "same" {
							t.Fatalf("written=%s", b)
						}
						clock.sleepFn(time.Second)
					}
					clock.sleepFn(d)
				},
			})
			want := "桌面授权已全部就绪"
			if tc.name == "error" {
				want = "桌面授权检测失败"
			}
			if polls != 1 || !strings.Contains(out.String(), want) {
				t.Fatalf("polls=%d output=%s", polls, out.String())
			}
		})
	}
}

// TestWaitDesktopPermissionsReadyFromStateFile 行为验收 4（全部已授权）：
// 真实读盘，首读即 ready → 打印等待头、逐项进度与就绪行后立即返回，不进
// 入轮询。改坏渲染或 ready 判定，本测试变红。
func TestWaitDesktopPermissionsReadyFromStateFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, permissionStateFilename)
	raw := []byte(`{"items":{"accessibility":"granted","automation":"unknown","screen_recording":"granted"},"started_at":"2026-11-16T12:00:00Z","checked_at":"2026-11-16T12:00:00Z","requested":true,"guided":true,"grant_target":"/opt/aru/bin/aru","ready":true}`)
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
	deniedRaw := []byte(`{"items":{"accessibility":"denied","automation":"unknown","screen_recording":"denied"},"started_at":"2026-11-16T12:00:00Z","checked_at":"2026-11-16T12:00:00Z","requested":true,"guided":true,"grant_target":"/opt/aru/bin/aru","ready":false}`)
	grantedRaw := []byte(`{"items":{"accessibility":"granted","automation":"unknown","screen_recording":"granted"},"started_at":"2026-11-16T12:00:00Z","checked_at":"2026-11-16T12:00:01Z","requested":true,"guided":true,"grant_target":"/opt/aru/bin/aru","ready":true}`)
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
		"请在「系统设置 → 隐私与安全性」的对应列表中授权 /opt/aru/bin/aru（这是正在运行的 aru 本体，不是 agent-desktop）；如果列表里没有 aru，请点「＋」添加此路径\n" +
		PermissionDeniedHint + "。\n" +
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
	deniedRaw := []byte(`{"items":{"accessibility":"denied","automation":"unknown","screen_recording":"denied"},"started_at":"2026-11-16T12:00:00Z","checked_at":"2026-11-16T12:00:00Z","requested":true,"guided":true,"ready":false}`)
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

func TestPermissionGuideContinuesAfterStateWriteFailure(t *testing.T) {
	dir := t.TempDir()
	n := newDesktopProbeNode(t, dir)
	n.permissionGuideProgress.begin()
	if n.statusMessage().Status == proto.DeviceOnline {
		t.Fatal("unobserved desktop is online")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	checks := 0
	sleeps := 0
	tmp := filepath.Join(dir, permissionStateFilename+".tmp")
	d := permissionGuideDeps{dataDir: dir, stateMu: &n.permissionGuideMu, progress: &n.permissionGuideProgress, executable: func() (string, error) { return "/aru", nil }, now: time.Now,
		run: func([]string) ([]byte, int, error) {
			checks++
			return permissionRecording(t, "permissions_granted.out"), 0, nil
		},
		log: func(string) {}, sleep: func(time.Duration) {
			sleeps++
			msg := n.statusMessage()
			if sleeps == 2 && (msg.Status == proto.DeviceOnline || !strings.Contains(msg.Reason, "permission-state-write-failed")) {
				t.Fatalf("write failure status=%+v", msg)
			}
			if sleeps != 2 && msg.Status != proto.DeviceOnline {
				t.Fatalf("successful observation status=%+v", msg)
			}
			if sleeps == 1 {
				if err := os.Mkdir(tmp, 0700); err != nil {
					t.Fatal(err)
				}
			}
			if sleeps == 2 {
				if err := os.Remove(tmp); err != nil {
					t.Fatal(err)
				}
			}
			if sleeps == 3 {
				cancel()
			}
		}}
	runPermissionGuide(ctx, d)
	if checks != 3 {
		t.Fatalf("checks=%d want 3 after write failure", checks)
	}
}
