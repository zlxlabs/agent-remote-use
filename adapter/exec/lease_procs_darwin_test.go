//go:build darwin

package exec

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

// TestDarwinLeaseProcJSONIsObserveOnly 锁死 darwin 发布契约：真实 starter
// 在 afterStart 之后产出 {"mode":"observe_only","pgid":<pid>}，且不携带
// Linux 强身份字段。改回空字符串或改字段名会红。
func TestDarwinLeaseProcJSONIsObserveOnly(t *testing.T) {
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

// TestPublishLeaseProcAtomicallyRenamesObserveOnly 锁死原子发布：临时文件经
// os.Rename 替换 0 字节启动意图，产物是 starter 实际发出的 observe_only JSON。
// 跳过 darwin 的 publish（旧行为）会让文件保持 0 字节，本测试变红。
func TestPublishLeaseProcAtomicallyRenamesObserveOnly(t *testing.T) {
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
	want := `{"mode":"observe_only","pgid":4242}`
	err = publishLeaseProc(path, observeOnlyPublisher{raw: want})
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Fatalf("published %q, want %q", got, want)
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
}

type observeOnlyPublisher struct{ raw string }

func (observeOnlyPublisher) beforeStart(*exec.Cmd) error      { return nil }
func (observeOnlyPublisher) afterStart(*exec.Cmd) error       { return nil }
func (observeOnlyPublisher) terminate(context.Context) error  { return nil }
func (observeOnlyPublisher) release()                         {}
func (observeOnlyPublisher) cleanup(context.Context) error    { return nil }
func (observeOnlyPublisher) retainForLease() bool             { return false }
func (observeOnlyPublisher) signalOf(*os.ProcessState) string { return "" }
func (p observeOnlyPublisher) leaseProcJSON() string          { return p.raw }
