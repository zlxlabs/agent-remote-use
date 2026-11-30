//go:build !windows

package ego

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestLegacyPIDFileWithLiveProcessRefusesStartupWithoutKilling(t *testing.T) {
	owner, dir, paths := newFixtureAdapter(t, "")
	invokeScript(t, OpenSlots(owner)[0], "L1", "D-original", "console.log('original')")
	pid := assertLivePIDRecord(t, dir, owner.profileDir())
	pidPath := filepath.Join(owner.profileDir(), orphanPIDFile)
	// Pre-start-time producers wrote the decimal PID without a newline.
	legacy := strconv.Itoa(pid)
	must(t, os.WriteFile(pidPath, []byte(legacy), 0o600))

	consumer, err := New(owner.cfg)
	must(t, err)
	t.Cleanup(func() { _ = consumer.Close() })
	consumer.LeaseGranted("L2")
	raw := []byte(mustJSON(Internal{Params: json.RawMessage(`{"script":"MUST_NOT_START_LEGACY"}`), LeaseID: "L2", DispatchID: "D-legacy-live"}))
	_, err = consumer.Invoke("run_script", raw)
	if !proto.Is(err, proto.TOOL_UNAVAILABLE) || !strings.Contains(err.Error(), fmt.Sprintf("legacy PID file exists and PID %d is still running", pid)) {
		t.Errorf("startup error = %v, want TOOL_UNAVAILABLE explaining that the legacy PID is still running", err)
	}
	if !processAlive(pid) {
		t.Fatal("recovery killed a live PID from a legacy record")
	}
	if got := readTestFile(t, pidPath); got != legacy {
		t.Fatalf("legacy record changed: got %q, want %q", got, legacy)
	}
	if strings.Contains(readTestFile(t, paths.cliStdin), "MUST_NOT_START_LEGACY") {
		t.Fatal("the refused call reached the CLI")
	}
}

func TestLegacyPIDFileWithDeadProcessIsRemovedBeforeStartup(t *testing.T) {
	a, dir, _ := newFixtureAdapter(t, "")
	dead := exec.Command("true")
	must(t, dead.Run())
	pid := dead.Process.Pid
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("legacy PID %d is not known dead: %v", pid, err)
	}
	must(t, os.MkdirAll(a.profileDir(), 0o700))
	pidPath := filepath.Join(a.profileDir(), orphanPIDFile)
	must(t, os.WriteFile(pidPath, []byte(strconv.Itoa(pid)), 0o600))

	checked := false
	a.cfg.GOOS = func() string {
		if !checked { // First CLI lookup is Health, before starting the new app.
			checked = true
			if _, err := os.Stat(pidPath); !os.IsNotExist(err) {
				t.Fatalf("dead legacy record not removed before startup: %v", err)
			}
		}
		return runtime.GOOS
	}
	a.LeaseGranted("L1")
	invokeScript(t, OpenSlots(a)[0], "L1", "D-legacy-dead", "console.log('started')")
	if newPID := assertLivePIDRecord(t, dir, a.profileDir()); !checked || newPID == pid {
		t.Fatalf("startup did not replace the dead legacy record: old=%d new=%d", pid, newPID)
	}
}

func assertLivePIDRecord(t *testing.T, dir, profileDir string) int {
	t.Helper()
	pid := fakeInstancePID(t, dir)
	if !processAlive(pid) {
		t.Fatalf("app PID %d is not alive", pid)
	}
	start, err := processStartTime(pid)
	must(t, err)
	if got, want := readTestFile(t, filepath.Join(profileDir, orphanPIDFile)), fmt.Sprintf("%d %s\n", pid, start); got != want {
		t.Fatalf("persisted PID record = %q, want %q", got, want)
	}
	return pid
}
