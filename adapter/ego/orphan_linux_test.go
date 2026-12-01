package ego

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestStartupDoesNotExposeOrphanProcReadFailure(t *testing.T) {
	owner, dir, _ := newFixtureAdapter(t, "")
	owner.LeaseGranted("L1")
	invokeScript(t, OpenSlots(owner)[0], "L1", "D-original", "console.log('original')")
	pid := assertLivePIDRecord(t, dir, owner.profileDir())
	pidFile := filepath.Join(owner.profileDir(), orphanPIDFile)
	originalRecord := readTestFile(t, pidFile)

	for _, tc := range []struct {
		file   string
		reason string
	}{
		{"cmdline", "orphan process arguments could not be read"},
		{"stat", "orphan process start time could not be read"},
	} {
		t.Run(tc.file, func(t *testing.T) {
			// Inject disappearance after the liveness check against a real producer record.
			procPath := filepath.Join("/proc", strconv.Itoa(pid), tc.file)
			procErr := &os.PathError{Op: "open", Path: procPath, Err: fs.ErrNotExist}
			read := readProcFile
			t.Cleanup(func() { readProcFile = read })
			readProcFile = func(path string) ([]byte, error) {
				if path == procPath {
					return nil, procErr
				}
				return read(path)
			}

			consumer, err := New(owner.cfg)
			must(t, err)
			t.Cleanup(func() { _ = consumer.Close() })
			in := Internal{Params: json.RawMessage(`{"script":"must not start a replacement"}`), LeaseID: "L2", DispatchID: "D-orphan-" + tc.file}
			logs, err := invokeWithStartupLog(t, consumer, in)
			assertPrivateProcDiagnostic(t, err, logs, in, pid, procErr, "ego orphan PID recovery failed: "+tc.reason)
			if !processAlive(pid) || readTestFile(t, pidFile) != originalRecord {
				t.Fatal("failed inspection killed the process or changed the PID record")
			}
		})
	}
}

func TestStartupDoesNotExposeNewProcessProcReadFailure(t *testing.T) {
	a, _, paths := newFixtureAdapter(t, "")
	var procErr *os.PathError
	var pid int
	read := readProcFile
	t.Cleanup(func() { readProcFile = read })
	readProcFile = func(path string) ([]byte, error) {
		procDir := filepath.Dir(path)
		var err error
		pid, err = strconv.Atoi(filepath.Base(procDir))
		if err != nil || pid <= 0 || filepath.Dir(procDir) != "/proc" || filepath.Base(path) != "stat" {
			t.Errorf("unexpected process start time path: %s", path)
		}
		procErr = &os.PathError{Op: "open", Path: path, Err: fs.ErrNotExist}
		return nil, procErr
	}

	in := Internal{Params: json.RawMessage(`{"script":"must not run without identity"}`), LeaseID: "L1", DispatchID: "D-new-stat"}
	logs, err := invokeWithStartupLog(t, a, in)
	if procErr == nil {
		t.Fatal("startup did not read the new process identity")
	}
	assertPrivateProcDiagnostic(t, err, logs, in, pid, procErr, "ego instance identity could not be recorded: process start time could not be read")
	if _, err := os.Stat(filepath.Join(a.profileDir(), orphanPIDFile)); !os.IsNotExist(err) {
		t.Errorf("startup published a record without a process identity: %v", err)
	}
	if _, err := os.Stat(paths.cliStdin); !os.IsNotExist(err) {
		t.Errorf("startup sent a script to the CLI without a process identity: %v", err)
	}
}

func invokeWithStartupLog(t *testing.T, a *Adapter, in Internal) (string, error) {
	t.Helper()
	a.LeaseGranted(in.LeaseID)
	var logs bytes.Buffer
	previousLogOutput := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(previousLogOutput)
	_, err := a.Invoke("run_script", []byte(mustJSON(in)))
	return logs.String(), err
}

func assertPrivateProcDiagnostic(t *testing.T, err error, logs string, in Internal, pid int, procErr *os.PathError, want string) {
	t.Helper()
	if !proto.Is(err, proto.TOOL_UNAVAILABLE) {
		t.Fatalf("startup error = %v, want TOOL_UNAVAILABLE", err)
	}
	msg := err.Error()
	if !strings.Contains(msg, want) || strings.Contains(msg, strconv.Itoa(pid)) || strings.Contains(msg, "/proc/") || strings.Contains(msg, orphanPIDFile) {
		t.Errorf("startup error = %v, want %q without host PID, /proc path, or PID-file label", err, want)
	}
	context := fmt.Sprintf("call_id=- lease_id=%s device=- ego_process_startup_failed dispatch_id=%q pid=%d ", in.LeaseID, in.DispatchID, pid)
	if !strings.Contains(logs, context) || !strings.Contains(logs, procErr.Error()) {
		t.Errorf("node log missing call context or full process error: %q", logs)
	}
}
