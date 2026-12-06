//go:build linux || darwin

package exec

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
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
	if runtime.GOOS != "linux" {
		t.Skip("pidfd identity publish is linux-only")
	}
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

// TestDarwinLeaseProcJSONIsObserveOnly 锁死 darwin 发布契约：真实 starter
// 在 afterStart 之后产出 {"mode":"observe_only","pgid":<pid>}，且不携带
// Linux 强身份字段。改回空字符串或改字段名会红。
func TestDarwinLeaseProcJSONIsObserveOnly(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("observe_only producer is the darwin starter")
	}
	cmd := exec.Command("sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_, _ = cmd.Process.Wait()
	})
	s, err := newProcStarter()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.afterStart(cmd); err != nil {
		t.Fatal(err)
	}
	raw := s.leaseProcJSON()
	want, err := ObserveOnlyLeaseProcJSON(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	if raw != want {
		t.Fatalf("starter payload %q != ObserveOnlyLeaseProcJSON %q", raw, want)
	}
	var got struct {
		Mode      string `json:"mode"`
		PGID      int    `json:"pgid"`
		PID       int    `json:"pid"`
		StartTime string `json:"start_time"`
		BootID    string `json:"boot_id"`
	}
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("leaseProcJSON = %q: %v", raw, err)
	}
	if got.Mode != "observe_only" || got.PGID != cmd.Process.Pid || got.PID != 0 || got.StartTime != "" || got.BootID != "" {
		t.Fatalf("record = %+v, want observe_only pgid=%d and no strong identity", got, cmd.Process.Pid)
	}
}

// TestDarwinPublishLeaseProcReplacesEmptyIntent 锁死 darwin 不再跳过发布：
// 真实 starter 的 JSON 经临时文件 + os.Rename 替换 0 字节启动意图。
// 旧的 darwin 早退会让文件保持 0 字节，本测试变红。
func TestDarwinPublishLeaseProcReplacesEmptyIntent(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("darwin publish skip is the behavior under test")
	}
	cmd := exec.Command("sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pgid := cmd.Process.Pid
	t.Cleanup(func() {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		_, _ = cmd.Process.Wait()
	})
	s, err := newProcStarter()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.afterStart(cmd); err != nil {
		t.Fatal(err)
	}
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
	if err := publishLeaseProc(path, s); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := s.leaseProcJSON()
	if string(got) != want || len(got) == 0 {
		t.Fatalf("published %q, want producer payload %q", got, want)
	}
}
