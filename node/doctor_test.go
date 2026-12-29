package node

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/internal/testfake"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestMain(m *testing.M) {
	testfake.ExecHelper()
	os.Exit(m.Run())
}

func TestDoctorRequiresSnapshotAccessibility(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "agent-desktop")
	logPath := filepath.Join(t.TempDir(), "argv.log")
	script := `#!/bin/sh
printf '%s\n' "$*" >> "$ARU_ARGV_LOG"
case "$1" in
list-windows)
  printf '%s\n' '{"command":"list-windows","data":[{"id":"synthetic-window","title":"Synthetic title","app_name":"Synthetic app","pid":1,"bounds":{},"is_focused":false,"visible":true,"accessible":true,"process_instance":"synthetic-process"}],"ok":true,"version":"1.0.2"}'
  ;;
screenshot)
  printf '%s\n' '{"command":"screenshot","data":{"format":"png","height":1,"path":"synthetic-screen.png","scale_factor":1,"width":1},"ok":true,"version":"1.0.2"}'
  ;;
snapshot)
  printf '%s\n' 'PERM_DENIED: Accessibility permission not granted' >&2
  exit 1
  ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ARU_ARGV_LOG", logPath)
	rep, err := Doctor(bin)
	if err != nil {
		t.Fatal(err)
	}
	if rep.OK || rep.Permission != proto.DevicePermissionMissing {
		t.Fatalf("doctor must reject snapshot accessibility failure: %+v", rep)
	}
	argv, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(argv) != "list-windows\nscreenshot --window-id synthetic-window\nsnapshot --window-id synthetic-window\n" {
		t.Fatalf("doctor argv = %q", argv)
	}
}

func TestDoctorSurfaceReadFailureSuggestsWaitingNotReauthorization(t *testing.T) {
	otherSafe := `{"error":{"code":"PERM_DENIED","details":{"kind":"surface_read","ax_error":-25204},"disposition":{"retry":"safe"}}}`
	bin := filepath.Join(t.TempDir(), "agent-desktop")
	argvLog := filepath.Join(t.TempDir(), "argv.log")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$ARU_ARGV_LOG\"\nprintf '%s\\n' '" + otherSafe + "'\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ARU_ARGV_LOG", argvLog)
	rep, err := Doctor(bin)
	if err != nil {
		t.Fatal(err)
	}
	fixes := strings.Join(rep.Fixes, " ")
	if rep.OK || rep.DeviceStatus != proto.DeviceOnline || rep.Permission != proto.DeviceToolUnavailable {
		t.Fatalf("doctor status = %+v, want TOOL_UNAVAILABLE", rep)
	}
	if !strings.Contains(fixes, "temporary upstream accessibility surface read failure") || !strings.Contains(fixes, "next health check") || !strings.Contains(fixes, "do not reauthorize") {
		t.Fatalf("doctor fixes = %q, want wait for the upstream read failure and no reauthorization", fixes)
	}
	if strings.Contains(fixes, "grant accessibility") {
		t.Fatalf("doctor incorrectly suggests reauthorization: %q", fixes)
	}
	argv, err := os.ReadFile(argvLog)
	if err != nil {
		t.Fatal(err)
	}
	if string(argv) != "list-windows\n" {
		t.Fatalf("doctor actual argv = %q, want one list-windows call", argv)
	}
}

func TestDoctorAXError25211SuggestsResignAndReauthorize(t *testing.T) {
	fixture, err := os.ReadFile(filepath.Join("..", "adapter", "desktop", "testdata", "surface_read_retry_safe.json"))
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "agent-desktop")
	argvLog := filepath.Join(t.TempDir(), "argv.log")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$ARU_ARGV_LOG\"\nprintf '%s\\n' '" + strings.TrimSpace(string(fixture)) + "'\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ARU_ARGV_LOG", argvLog)
	rep, err := Doctor(bin)
	if err != nil {
		t.Fatal(err)
	}
	fixes := strings.Join(rep.Fixes, " ")
	if rep.OK || rep.DeviceStatus != proto.DeviceOnline || rep.Permission != proto.DevicePermissionMissing {
		t.Fatalf("doctor status = %+v, want PERMISSION_MISSING", rep)
	}
	if !strings.Contains(fixes, "authorization does not match") || !strings.Contains(fixes, "aru-node") || !strings.Contains(fixes, "docs/deploy.md") {
		t.Fatalf("doctor fixes = %q, want authorization mismatch hint for aru-node", fixes)
	}
	if strings.Contains(fixes, "do not reauthorize") {
		t.Fatalf("doctor incorrectly treats -25211 as temporary: %q", fixes)
	}
	argv, err := os.ReadFile(argvLog)
	if err != nil {
		t.Fatal(err)
	}
	if string(argv) != "list-windows\n" {
		t.Fatalf("doctor actual argv = %q, want one list-windows call", argv)
	}
}

func TestDoctorNoAccessibleWindowDoesNotReportMissingPermission(t *testing.T) {
	t.Setenv("ARU_FAKE_MODE", "no-accessible")
	rep, err := Doctor(buildDoctorFake(t))
	if err != nil || !rep.OK || !strings.Contains(strings.Join(rep.Notes, " "), "no accessible window to probe") {
		t.Fatalf("doctor report=%+v error=%v", rep, err)
	}
}

func TestDoctorScreenshotTimeoutIsNonFatalAndClassified(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "agent-desktop")
	script := `#!/bin/sh
printf '%s\n' "$*" >> "$ARU_ARGV_LOG"
case "$1" in
list-windows) printf '%s\n' '{"command":"list-windows","data":[{"id":"synthetic-window"}],"ok":true,"version":"1.0.2"}' ;;
screenshot)
  printf '%s\n' '{"ok":false,"error":{"code":"TIMEOUT","message":"capture exceeded upstream limit"}}'
  exit 1
  ;;
snapshot) printf '%s\n' '{"command":"snapshot","data":{},"ok":true,"version":"1.0.2"}' ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(t.TempDir(), "argv.log")
	t.Setenv("ARU_ARGV_LOG", logPath)
	rep, err := Doctor(bin)
	if err != nil {
		t.Fatal(err)
	}
	if !rep.OK || rep.Permission != "ok" {
		t.Fatalf("screenshot TIMEOUT must be nonfatal: %+v", rep)
	}
	argv, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(argv) != "list-windows\nscreenshot --window-id synthetic-window\nsnapshot --window-id synthetic-window\n" {
		t.Fatalf("doctor argv = %q", argv)
	}
	serialized, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(serialized), "capture timeout") {
		t.Fatalf("doctor output lacks capture timeout note: %s", serialized)
	}
}

func TestDoctorReportsResolvedPathAndPermissionMissing(t *testing.T) {
	bin := buildDoctorFake(t)
	t.Setenv("ARU_FAKE_MODE", "perm")
	rep, err := Doctor(bin)
	if err != nil {
		t.Fatal(err)
	}
	if rep.DesktopPath == "" {
		t.Fatal("expected resolved path")
	}
	if !strings.Contains(rep.DesktopPath, "agent-desktop") {
		t.Fatalf("path=%s", rep.DesktopPath)
	}
	if rep.OK {
		t.Fatal("expected not ok")
	}
	if rep.DeviceStatus != proto.DeviceOnline || rep.Permission != proto.DevicePermissionMissing {
		t.Fatalf("rep=%+v", rep)
	}
	if len(rep.Fixes) == 0 || !strings.Contains(rep.Fixes[0], rep.DesktopPath) {
		t.Fatalf("fixes=%v", rep.Fixes)
	}
	if rep.ScreenLockNote == "" || strings.Contains(rep.ScreenLockNote, "未实测") || rep.ScreenLock == "" || rep.ScreenLock == "unverified" {
		t.Fatalf("screen lock state=%q, note=%q", rep.ScreenLock, rep.ScreenLockNote)
	}
	// InteractiveSession 来自会话判定（linux 占位实现视为交互），不再只看 windows sid==0
	if !rep.InteractiveSession || rep.SessionID != 1 {
		t.Fatalf("session fields=%+v", rep)
	}
}

func TestDoctorReportsRealSymlinkPath(t *testing.T) {
	bin := buildDoctorFake(t)
	link := filepath.Join(t.TempDir(), "agent-desktop-link")
	if err := os.Symlink(bin, link); err != nil {
		t.Fatal(err)
	}
	want, err := filepath.Abs(bin)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := Doctor(link)
	if err != nil {
		t.Fatal(err)
	}
	if rep.DesktopPath != want {
		t.Fatalf("doctor desktop path = %q, want real target %q", rep.DesktopPath, want)
	}
}

func TestMacSigningScriptContract(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "packaging", "macos", "aru-signing.zsh"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, want := range []string{
		"setup", "install",
		"/usr/bin/openssl",
		"extendedKeyUsage=critical,codeSigning",
		"security set-key-partition-list -S apple-tool:,apple:,codesign: -s -k",
		"security add-trusted-cert -r trustRoot -p codeSign",
		"com.zlxlabs.aru",
		"com.zlxlabs.aru.agent-desktop",
		"codesign --force --sign",
		"--timestamp=none",
		"list-keychains -d user",
		"lock-keychain",
		"aru-node.new",
		"agent-desktop.new",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("signing script missing %q", want)
		}
	}
	for _, removed := range []string{"cmd_request", "com.zlxlabs.aru-node-grant", "node request-permissions"} {
		if strings.Contains(s, removed) {
			t.Errorf("signing script retains removed entry %q", removed)
		}
	}
	if strings.Contains(s, "add-trusted-cert -d") || strings.Contains(s, "-d -r trustRoot") {
		t.Fatal("add-trusted-cert must not use -d or the system domain")
	}
	if strings.Contains(s, "rm -f \"$key\"") && !strings.Contains(s, "rm -f \"$key\" \"$p12\"") {
		t.Fatal("setup must delete the plaintext key and p12")
	}
}

func buildDoctorFake(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "agent-desktop")
	if err := testfake.WriteCommand(bin, testfake.KindDesktop); err != nil {
		t.Fatalf("write fake agent-desktop: %v", err)
	}
	return bin
}
