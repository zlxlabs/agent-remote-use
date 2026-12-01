package ego

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestStartupDoesNotLabelProcReadFailureAsPIDFileError(t *testing.T) {
	owner, dir, _ := newFixtureAdapter(t, "")
	owner.LeaseGranted("L1")
	invokeScript(t, OpenSlots(owner)[0], "L1", "D-original", "console.log('original')")
	pid := assertLivePIDRecord(t, dir, owner.profileDir())
	pidFile := filepath.Join(owner.profileDir(), orphanPIDFile)
	originalRecord := readTestFile(t, pidFile)

	// Inject disappearance after the liveness check against a real producer record.
	procPath := filepath.Join("/proc", strconv.Itoa(pid), "cmdline")
	procErr := &os.PathError{Op: "open", Path: procPath, Err: fs.ErrNotExist}
	read := readProcFile
	t.Cleanup(func() { readProcFile = read })
	readProcFile = func(path string) ([]byte, error) {
		if path != procPath {
			t.Fatalf("unexpected process inspection path: %s", path)
		}
		return nil, procErr
	}

	consumer, err := New(owner.cfg)
	must(t, err)
	t.Cleanup(func() { _ = consumer.Close() })
	consumer.LeaseGranted("L2")
	raw := []byte(mustJSON(Internal{Params: json.RawMessage(`{"script":"must not start a replacement"}`), LeaseID: "L2", DispatchID: "D-proc-failure"}))
	_, err = consumer.Invoke("run_script", raw)
	if !proto.Is(err, proto.TOOL_UNAVAILABLE) || !strings.Contains(err.Error(), procErr.Error()) || strings.Contains(err.Error(), orphanPIDFile) {
		t.Fatalf("startup error = %v, want original /proc error without a PID-file label", err)
	}
	if !processAlive(pid) || readTestFile(t, pidFile) != originalRecord {
		t.Fatal("failed inspection killed the process or changed the PID record")
	}
}
