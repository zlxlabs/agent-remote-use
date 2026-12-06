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
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Errorf("published record should be removed after proven exit: %v", err)
				}
			}
			if live, err := ProcessGroupHasLiveMembers(pid); err != nil || live {
				t.Fatalf("group %d remains live=%t (err=%v)", pid, live, err)
			}
		})
	}
}

// TestPublishLeaseProcRenamesProducerJSON 锁死发布契约：临时文件经 os.Rename
// 原子替换 0 字节启动意图，落盘字节等于 ObserveOnlyLeaseProcJSON 发出的 JSON。
// 本测试在 Linux 上执行；darwin 跳过发布由 lease_procs_darwin_test.go 锁死。
func TestPublishLeaseProcRenamesProducerJSON(t *testing.T) {
	dir := t.TempDir()
	procs := filepath.Join(dir, "procs")
	if err := os.MkdirAll(procs, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(procs, "d_1.json")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	want, err := ObserveOnlyLeaseProcJSON(4242)
	if err != nil {
		t.Fatal(err)
	}
	if err := publishLeaseProc(path, jsonPublisher{raw: want}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("published %q, want producer payload %q", got, want)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if len(entry.Name()) >= 6 && entry.Name()[:6] == ".proc-" {
			t.Fatalf("temp publish file %s was not renamed away", entry.Name())
		}
	}
	var rec struct {
		Mode string `json:"mode"`
		PGID int    `json:"pgid"`
	}
	if err := json.Unmarshal(got, &rec); err != nil || rec.Mode != "observe_only" || rec.PGID != 4242 {
		t.Fatalf("consumer-facing record = %+v err=%v", rec, err)
	}
}

type jsonPublisher struct{ raw string }

func (jsonPublisher) beforeStart(*exec.Cmd) error      { return nil }
func (jsonPublisher) afterStart(*exec.Cmd) error       { return nil }
func (jsonPublisher) terminate(context.Context) error  { return nil }
func (jsonPublisher) release()                         {}
func (jsonPublisher) cleanup(context.Context) error    { return nil }
func (jsonPublisher) retainForLease() bool             { return false }
func (jsonPublisher) signalOf(*os.ProcessState) string { return "" }
func (p jsonPublisher) leaseProcJSON() string          { return p.raw }
