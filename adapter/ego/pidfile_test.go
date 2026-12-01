//go:build !windows

package ego

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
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
	var logs bytes.Buffer
	previousLogOutput := log.Writer()
	log.SetOutput(&logs)
	_, err = consumer.Invoke("run_script", raw)
	log.SetOutput(previousLogOutput)
	if !proto.Is(err, proto.TOOL_UNAVAILABLE) || !strings.Contains(err.Error(), "process from legacy PID record is still running; refusing to terminate without a start time") {
		t.Errorf("startup error = %v, want TOOL_UNAVAILABLE explaining why the live legacy process cannot be terminated", err)
	}
	if err != nil && strings.Contains(err.Error(), legacy) {
		t.Error("startup error exposes the host PID")
	}
	if !strings.Contains(logs.String(), `call_id=- lease_id=L2 device=- ego_legacy_pid_live dispatch_id="D-legacy-live" pid=`+legacy+"\n") {
		t.Error("node log did not record the refused PID with its call context")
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

func TestStartupLabelsPIDFileWriteFailure(t *testing.T) {
	a, dir, _ := newFixtureAdapter(t, "")
	must(t, os.MkdirAll(a.profileDir(), 0o700))
	// Reading the dangling marker reports ENOENT, but writing cannot create
	// its target because the target's parent does not exist.
	must(t, os.Symlink(filepath.Join(dir, "absent", "marker"), filepath.Join(a.profileDir(), orphanPIDFile)))
	a.LeaseGranted("L1")
	raw := []byte(mustJSON(Internal{Params: json.RawMessage(`{"script":"must not run"}`), LeaseID: "L1", DispatchID: "D-pid-write"}))
	_, err := a.Invoke("run_script", raw)
	if !proto.Is(err, proto.TOOL_UNAVAILABLE) || !strings.Contains(err.Error(), "ego instance identity could not be recorded: open aru-ego.pid:") || strings.Contains(err.Error(), dir) {
		t.Fatalf("startup error = %v, want a labeled PID-file write failure without its host directory", err)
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
