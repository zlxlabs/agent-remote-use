package node

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// writePermissionObservation 用与生产 writePermissionFile 同源的结构体生成
// permissions.json 字节（序列化形状不可能漂移），写入节点数据目录。
func writePermissionObservation(t *testing.T, dir string, items map[string]string) {
	t.Helper()
	f := PermissionStateFile{
		Items:       items,
		CheckedAt:   time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC),
		GrantTarget: "/usr/local/bin/aru",
	}
	if err := writePermissionFile(filepath.Join(dir, permissionStateFilename), f); err != nil {
		t.Fatal(err)
	}
}

func newDesktopProbeNode(t *testing.T, dataDir string) *Node {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "agent-desktop")
	argvLog := filepath.Join(t.TempDir(), "argv.log")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$ARU_ARGV_LOG\"\nprintf '%s\\n' '{\"data\":[{\"id\":\"window-1\",\"accessible\":true}]}'\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ARU_ARGV_LOG", argvLog)
	n, err := New(Config{
		GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1",
		DesktopBin: bin, DataDir: dataDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(argvLog) })
	return n
}

func argvProbeCalls(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(os.Getenv("ARU_ARGV_LOG"))
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestDesktopHealthKeepsFailureBeforeTransient(t *testing.T) {
	fixture, err := os.ReadFile("../adapter/desktop/testdata/surface_read_retry_safe.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, failure := range []string{"permission observation", "upstream denial"} {
		t.Run(failure, func(t *testing.T) {
			dir := t.TempDir()
			n := newDesktopProbeNode(t, dir)
			response := filepath.Join(t.TempDir(), "response")
			t.Setenv("ARU_PROBE_RESPONSE", response)
			script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$ARU_ARGV_LOG\"\ncat \"$ARU_PROBE_RESPONSE\"\nexit 1\n"
			if err := n.cfg.Probe.DesktopHealth(); err != nil {
				t.Fatalf("initial health = %v, want healthy", err)
			}
			if err := os.WriteFile(n.cfg.DesktopBin, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			before := argvProbeCalls(t)
			if failure == "permission observation" {
				writePermissionObservation(t, dir, map[string]string{"accessibility": "granted", "screen_recording": "denied"})
			} else if err := os.WriteFile(response, []byte(`{"error":{"code":"PERM_DENIED","message":"denied"}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := n.cfg.Probe.DesktopHealth(); err == nil {
				t.Fatal("intermediate failure reported healthy")
			}
			if failure == "permission observation" {
				if got := argvProbeCalls(t); got != before {
					t.Fatalf("permission failure invoked upstream: before %q, after %q", before, got)
				}
				writePermissionObservation(t, dir, map[string]string{"accessibility": "granted", "screen_recording": "granted"})
			}
			if err := os.WriteFile(response, fixture, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := n.cfg.Probe.DesktopHealth(); !proto.Is(err, proto.PERMISSION_MISSING) {
				t.Fatalf("transient after failure = %v, want PERMISSION_MISSING", err)
			}
			wantCalls := before + "list-windows\n"
			if failure == "upstream denial" {
				wantCalls += "list-windows\n"
			}
			if got := argvProbeCalls(t); got != wantCalls {
				t.Fatalf("upstream argv = %q, want %q", got, wantCalls)
			}
		})
	}
}

// TestPermissionDeniedObservationRejectsDesktopAndAllowsBrowser 穿过真实入口
// （New 挂载 → statusMessage 帧组装 → checkDeviceReady 资源门）：授权观察
// screen_recording=denied 时设备帧 permission_missing + desktop_only=true，
// desktop:agent-desktop 申请被拒而浏览器与 desktop:cua 不受株连；改回
// granted 后恢复 online。改坏权限门判定或网关分区判据，本测试变红。
func TestPermissionDeniedObservationRejectsDesktopAndAllowsBrowser(t *testing.T) {
	dir := t.TempDir()
	n := newDesktopProbeNode(t, dir)
	writePermissionObservation(t, dir, map[string]string{"accessibility": "granted", "screen_recording": "denied"})

	msg := n.statusMessage()
	if msg.Type != proto.WSDeviceStatus || msg.Status != proto.DevicePermissionMissing || !msg.DesktopOnly {
		t.Fatalf("device status frame = %+v, want permission_missing desktop_only=true", msg)
	}
	if !strings.Contains(msg.Reason, "screen_recording") || !strings.Contains(msg.Reason, "denied") {
		t.Fatalf("reason = %q, want the ungranted item and its observed state", msg.Reason)
	}
	// 跨发布边界：device_status 是节点→网关的序列化边界，断言实际发出的帧字段。
	wire, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(wire), `"status":"permission_missing"`) || !strings.Contains(string(wire), `"desktop_only":true`) {
		t.Fatalf("device_status frame bytes = %s, want status and desktop_only fields", wire)
	}
	// 明确 denied 立即生效：授权观察短路在探活命令之前，不上游 exec。
	if got := argvProbeCalls(t); got != "" {
		t.Fatalf("denied observation must short-circuit before probe, upstream argv = %q", got)
	}
	if err := n.checkDeviceReady("desktop:agent-desktop"); err == nil || !strings.HasPrefix(err.Error(), proto.PERMISSION_MISSING) {
		t.Fatalf("checkDeviceReady(desktop) = %v, want PERMISSION_MISSING", err)
	}
	if err := n.checkDeviceReady("browser:webbridge:work"); err != nil {
		t.Fatalf("checkDeviceReady(browser) = %v, want nil (desktop-only must not spill over)", err)
	}
	if err := n.checkDeviceReady("desktop:cua"); err != nil {
		t.Fatalf("checkDeviceReady(desktop:cua) = %v, want nil (desktop-only must not spill over)", err)
	}

	// 重新授权后恢复 online，desktop 可借。
	writePermissionObservation(t, dir, map[string]string{"accessibility": "granted", "screen_recording": "granted"})
	msg = n.statusMessage()
	if msg.Status != proto.DeviceOnline || msg.DesktopOnly {
		t.Fatalf("status after grant = %+v, want online", msg)
	}
	if err := n.checkDeviceReady("desktop:agent-desktop"); err != nil {
		t.Fatalf("checkDeviceReady(desktop) after grant = %v, want nil", err)
	}
	if !strings.Contains(argvProbeCalls(t), "list-windows") {
		t.Fatalf("granted observation must fall through to the probe, upstream argv = %q", argvProbeCalls(t))
	}
}

func TestPermissionObservationAbsentKeepsHealthPath(t *testing.T) {
	n := newDesktopProbeNode(t, t.TempDir())
	msg := n.statusMessage()
	if msg.Status != proto.DeviceOnline || msg.DesktopOnly {
		t.Fatalf("status without permissions.json = %+v, want online (behavior unchanged)", msg)
	}
	if err := n.checkDeviceReady("desktop:agent-desktop"); err != nil {
		t.Fatalf("checkDeviceReady(desktop) = %v, want nil", err)
	}
}

func TestPermissionObservationUnreadableFailsClosed(t *testing.T) {
	dir := t.TempDir()
	n := newDesktopProbeNode(t, dir)
	if err := os.WriteFile(filepath.Join(dir, permissionStateFilename), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	msg := n.statusMessage()
	if msg.Status != proto.DevicePermissionMissing || !msg.DesktopOnly {
		t.Fatalf("status with unreadable observation = %+v, want permission_missing desktop_only=true", msg)
	}
	if !strings.Contains(msg.Reason, "unreadable") {
		t.Fatalf("reason = %q, want the unreadable-observation cause", msg.Reason)
	}
	for _, part := range []string{"permissions.json", "delete", "restart"} {
		if !strings.Contains(msg.Reason, part) {
			t.Fatalf("reason = %q, want %q", msg.Reason, part)
		}
	}
	checks, requests, opens := 0, 0, 0
	var logs []string
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	deps := permissionGuideDeps{
		dataDir: dir,
		run: func(argv []string) ([]byte, int, error) {
			if len(argv) > 1 {
				requests++
			}
			checks++
			return permissionRecording(t, "permissions_granted.out"), 0, nil
		},
		open:        func([]string) (int, error) { opens++; return 0, nil },
		executable:  func() (string, error) { return "/opt/aru/bin/aru", nil },
		fingerprint: func(string) (string, error) { return "fingerprint", nil },
		now:         time.Now,
		sleep:       func(time.Duration) { cancel() },
		log:         func(s string) { logs = append(logs, s) },
	}
	runPermissionGuide(ctx, deps)
	if checks != 0 || !strings.Contains(strings.Join(logs, "\n"), "delete this file and restart") {
		t.Fatalf("checks=%d logs=%v; corrupt state must stop with recovery steps", checks, logs)
	}
	path := filepath.Join(dir, permissionStateFilename)
	if raw, err := os.ReadFile(path); err != nil || string(raw) != "{broken" {
		t.Fatalf("corrupt state changed: %q, %v", raw, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	runPermissionGuide(ctx, deps)
	runPermissionRequest(ctx, deps)
	if checks != 2 || requests != 0 || opens != 0 || n.statusMessage().Status != proto.DeviceOnline {
		t.Fatalf("after recovery checks=%d requests=%d opens=%d status=%+v", checks, requests, opens, n.statusMessage())
	}
}

func TestPermissionObservationMissingItemFailsClosed(t *testing.T) {
	dir := t.TempDir()
	n := newDesktopProbeNode(t, dir)
	// 缺 screen_recording 键：state 取零值 ""，只认 "granted"，fail closed。
	writePermissionObservation(t, dir, map[string]string{"accessibility": "granted"})
	msg := n.statusMessage()
	if msg.Status != proto.DevicePermissionMissing || !msg.DesktopOnly {
		t.Fatalf("status with missing item = %+v, want permission_missing", msg)
	}
	if !strings.Contains(msg.Reason, `screen_recording=""`) {
		t.Fatalf("reason = %q, want screen_recording with empty observed state", msg.Reason)
	}
}

// TestTransient25211DebounceAcrossStatusTicks 用可注入 StatusTicks 驱动真实
// statusLoop：上次成功后单次 -25211 不降级（打 desktop_probe_transient 日志），
// 连续第 2 次降级，恢复成功后计数清零。改坏去抖判定，本测试变红。
func TestTransient25211DebounceAcrossStatusTicks(t *testing.T) {
	fixture, err := os.ReadFile(filepath.Join("..", "adapter", "desktop", "testdata", "surface_read_retry_safe.json"))
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "agent-desktop")
	flag := filepath.Join(t.TempDir(), "transient-25211")
	script := "#!/bin/sh\nif [ -e \"$ARU_25211_FLAG\" ]; then\n  printf '%s\\n' '" + strings.TrimSpace(string(fixture)) + "'\nelse\n  printf '%s\\n' '{\"data\":[{\"id\":\"window-1\",\"accessible\":true}]}'\nfi\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	var logBuf strings.Builder
	oldLog := log.Writer()
	log.SetOutput(&logBuf)
	defer log.SetOutput(oldLog)

	n, err := New(Config{
		GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1",
		DesktopBin: bin, DataDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ARU_25211_FLAG", flag)
	// statusLoop 只认 n.cfg.StatusTicks；可注入 tick 替代真实 5 秒 Ticker。
	ticks := make(chan struct{})
	n.cfg.StatusTicks = ticks
	frames := make(chan proto.WSMessage, 16)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go n.statusLoop(ctx, func(m proto.WSMessage) error { frames <- m; return nil })

	expect := func(wantStatus string, wantOnly bool) proto.WSMessage {
		t.Helper()
		ticks <- struct{}{}
		msg := <-frames
		if msg.Status != wantStatus || msg.DesktopOnly != wantOnly {
			t.Fatalf("status frame = %+v, want %s desktop_only=%t", msg, wantStatus, wantOnly)
		}
		return msg
	}

	<-frames // 初始帧
	if msg := expect(proto.DeviceOnline, false); msg.Type != proto.WSDeviceStatus {
		t.Fatalf("frame type = %q", msg.Type)
	}
	if err := os.WriteFile(flag, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	expect(proto.DeviceOnline, false)           // 上次成功后首次 -25211：保留
	expect(proto.DevicePermissionMissing, true) // 连续第 2 次：降级
	if !strings.Contains(logBuf.String(), "desktop_probe_transient") || !strings.Contains(logBuf.String(), "device=mac1") {
		t.Fatalf("held transient log = %q, want desktop_probe_transient with device", logBuf.String())
	}
	logBuf.Reset()
	if err := os.Remove(flag); err != nil {
		t.Fatal(err)
	}
	expect(proto.DeviceOnline, false) // 恢复成功
	if err := os.WriteFile(flag, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	expect(proto.DeviceOnline, false)           // 计数已清零：单次再次保留
	expect(proto.DevicePermissionMissing, true) // 再连续一次：降级
	if !strings.Contains(logBuf.String(), "desktop_probe_transient") {
		t.Fatalf("held transient log after reset = %q", logBuf.String())
	}
}

func TestStoppedPermissionObserverCannotBeClearedByRequest(t *testing.T) {
	dir := t.TempDir()
	n := newDesktopProbeNode(t, dir)
	n.permissionGuideProgress.begin()
	path := filepath.Join(dir, permissionStateFilename)
	if err := os.WriteFile(path, []byte("{broken"), 0600); err != nil {
		t.Fatal(err)
	}
	calls := 0
	d := permissionGuideDeps{dataDir: dir, stateMu: &n.permissionGuideMu, progress: &n.permissionGuideProgress,
		executable: func() (string, error) { return "/aru", nil }, fingerprint: func(string) (string, error) { return "fingerprint", nil },
		now: time.Now, log: func(string) {}, sleep: func(time.Duration) { t.Fatal("corrupt file must stop") },
		run: func([]string) ([]byte, int, error) {
			calls++
			return permissionRecording(t, "permissions_granted.out"), 0, nil
		},
	}
	runPermissionGuide(context.Background(), d)
	before := n.statusMessage()
	if before.Status != proto.DevicePermissionMissing || !strings.Contains(before.Reason, "delete this file and restart") {
		t.Fatalf("stopped status = %+v", before)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	runPermissionRequest(context.Background(), d)
	after := n.statusMessage()
	if calls != 1 || after.Status != proto.DevicePermissionMissing || after.Reason != before.Reason {
		t.Fatalf("calls=%d before=%+v after=%+v", calls, before, after)
	}

	// Cancellation is not a permanent stop, even when resolution fails as it fires.
	n2 := newDesktopProbeNode(t, t.TempDir())
	n2.permissionGuideProgress.begin()
	ctx, cancel := context.WithCancel(context.Background())
	d2 := d
	d2.dataDir = n2.cfg.DataDir
	d2.stateMu = &n2.permissionGuideMu
	d2.progress = &n2.permissionGuideProgress
	d2.executable = func() (string, error) { cancel(); return "", context.Canceled }
	runPermissionGuide(ctx, d2)
	d2.executable = func() (string, error) { return "/aru", nil }
	runPermissionRequest(context.Background(), d2)
	if msg := n2.statusMessage(); msg.Status != proto.DeviceOnline {
		t.Fatalf("cancellation must not permanently stop observation: %+v", msg)
	}
}
