//go:build linux

package exec

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

type pausedProcIdentity struct {
	posixProcStarter
	started chan int
	resume  chan struct{}
	fail    bool
}

func (s *pausedProcIdentity) afterStart(cmd *exec.Cmd) error {
	if err := s.posixProcStarter.afterStart(cmd); err != nil {
		return err
	}
	s.started <- cmd.Process.Pid
	<-s.resume
	return nil
}

func (s *pausedProcIdentity) leaseProcJSON() string {
	if s.fail {
		return ""
	}
	return s.posixProcStarter.leaseProcJSON()
}

func TestExecProcessStartIntentBeforePublishingIdentity(t *testing.T) {
	for _, fail := range []bool{false, true} {
		name := "publish"
		if fail {
			name = "identity unavailable"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			a := New(dir)
			s := &pausedProcIdentity{started: make(chan int, 1), resume: make(chan struct{}), fail: fail}
			a.starterFactory = func() (procStarter, error) { return s, nil }
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := a.InvokeContext(ctx, "exec", testParams(dir, "sleep", "60"))
				done <- err
			}()
			var pid int
			select {
			case pid = <-s.started:
			case err := <-done:
				t.Fatalf("exec finished before the afterStart pause: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("exec did not start")
			}
			path := filepath.Join(dir, "leases", "L1", "procs", "d_1.json")
			b, err := os.ReadFile(path)
			if err != nil || len(b) != 0 {
				t.Errorf("while child is live but identity is unknown, disk must contain the empty intent: bytes=%q err=%v", b, err)
			}
			// Permit publish/cleanup to finish; cancel is delivered even though no handle is registered yet.
			cancel()
			close(s.resume)
			select {
			case err = <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("exec did not exit")
			}
			if fail {
				if !proto.Is(err, proto.INTERNAL) {
					t.Errorf("exec error = %v, want INTERNAL after identity failure", err)
				}
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Errorf("resolved startup intent should be removed after killing the process: %v", err)
				}
			} else {
				must(t, err)
				var rec leaseProc
				b, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(b, &rec); err != nil || rec.PID != pid || rec.StartTime == "" || rec.BootID == "" {
					t.Errorf("bad published process identity for pid %d: %q (%v)", pid, b, err)
				}
			}
			if live, err := ProcessGroupHasLiveMembers(pid); err != nil || live {
				t.Fatalf("group %d remains live=%t (err=%v)", pid, live, err)
			}
		})
	}
}
