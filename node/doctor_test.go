package node

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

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
	if rep.DeviceStatus != proto.DevicePermissionMissing && rep.Permission != proto.DevicePermissionMissing {
		t.Fatalf("rep=%+v", rep)
	}
	if len(rep.Fixes) == 0 || !strings.Contains(rep.Fixes[0], rep.DesktopPath) {
		t.Fatalf("fixes=%v", rep.Fixes)
	}
	if rep.ScreenLockNote == "" || !strings.Contains(rep.ScreenLockNote, "未实测") {
		t.Fatalf("lock note=%s", rep.ScreenLockNote)
	}
	// InteractiveSession 来自会话判定（linux 占位实现视为交互），不再只看 windows sid==0
	if !rep.InteractiveSession || rep.SessionID != 1 {
		t.Fatalf("session fields=%+v", rep)
	}
}

func TestLaunchAgentScriptExecsAru(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "packaging", "macos", "aru-node.zsh"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if !strings.Contains(s, "exec ") || !strings.Contains(s, "node run") {
		t.Fatalf("script must exec aru node: %s", s)
	}
	if strings.Contains(s, "cgo") {
		t.Fatal("script must not involve cgo")
	}
	if strings.Contains(s, `--token "$ARU_TOKEN"`) {
		t.Fatal("LaunchAgent script must not expose the token in argv")
	}
	plist, err := os.ReadFile(filepath.Join("..", "packaging", "macos", "com.zlxlabs.aru-node.plist"))
	if err != nil {
		t.Fatal(err)
	}
	ps := string(plist)
	if !strings.Contains(ps, "/bin/zsh") {
		t.Fatal("LaunchAgent must start zsh, not aru")
	}
	if strings.Contains(ps, "aru node") {
		t.Fatal("LaunchAgent must not start aru directly")
	}
}

func buildDoctorFake(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "agent-desktop")
	src := filepath.Join("..", "adapter", "desktop", "testdata", "fake.go")
	cmd := exec.Command("go", "build", "-o", bin, src)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOFLAGS=-buildvcs=false")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fake: %s %v", out, err)
	}
	return bin
}
