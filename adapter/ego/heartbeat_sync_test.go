//go:build !windows

package ego

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// waitForFileContent blocks until the fixture wrote content into path. The
// wait ends on the file content itself; the only bound is the test's own
// deadline, so a loaded runner cannot turn a slow fixture into a failure.
func waitForFileContent(t *testing.T, path, content string) {
	t.Helper()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		if b, err := os.ReadFile(path); err == nil && strings.Contains(string(b), content) {
			return
		}
		select {
		case <-ticker.C:
		case <-t.Context().Done():
			t.Fatalf("gave up waiting for %q in %s: %v", content, path, t.Context().Err())
		}
	}
}

// waitForHeartbeatGrowth blocks until the app fixture published a heartbeat
// tick that is newer than the observed size. The fixture appends the
// heartbeat byte first and publishes the counter afterwards, so the wait ends
// on the fixture's observable event and never on elapsed time.
func waitForHeartbeatGrowth(t *testing.T, path string, initial int64) {
	t.Helper()
	dir := filepath.Dir(path)
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		tick, ok := readHeartbeatTick(dir)
		if ok && tick > initial {
			var size int64
			info, err := os.Stat(path)
			if err == nil {
				size = info.Size()
			}
			if err != nil || size <= initial {
				t.Fatalf("heartbeat tick %d did not grow %s: size=%d err=%v", tick, path, size, err)
			}
			return
		}
		select {
		case <-ticker.C:
		case <-t.Context().Done():
			t.Fatalf("heartbeat %s stopped before tick %d: %v", path, initial+1, t.Context().Err())
		}
	}
}

// readHeartbeatTick reads the tick counter the app fixture publishes beside
// the heartbeat file. The fixture replaces the counter atomically, so a
// missing counter only means the first heartbeat was not written yet.
func readHeartbeatTick(dir string) (int64, bool) {
	b, err := os.ReadFile(filepath.Join(dir, "heartbeat.tick"))
	if err != nil {
		return 0, false
	}
	tick, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return 0, false
	}
	return tick, true
}

// newHoldGate creates the FIFO that the stdout holder blocks on and returns
// its path together with the release function. The holder stays alive until
// the test releases it, so a descheduled test cannot lose the process it is
// asserting about. The test keeps a writer on the gate, so the holder also
// sees EOF when the test process exits and cannot outlive a crashed run.
func newHoldGate(t *testing.T) (string, func()) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hold.gate")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	// O_RDWR never blocks on a FIFO and counts as a writer, so the holder can
	// open the gate and wait on it instead of failing.
	f, err := os.OpenFile(path, os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	return path, func() { _ = f.Close() }
}
