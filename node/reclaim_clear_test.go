package node

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// clear 补完回收（#35）：网关显式 LeaseEnded=true 时，适配器清理成功后校验
// 并终止归属进程、删除租约目录；任一步失败回隔离、目录保留。删掉补完分支
// 或恢复无条件删目录会红。
func TestRunClearLeaseEndedCompletesReclaim(t *testing.T) {
	dir := t.TempDir()
	h := newNodeHarness(t, dir)
	leaseDir := filepath.Join(dir, "leases", "L1")
	if err := os.MkdirAll(leaseDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(leaseDir, "private.txt"), []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	// PID 非正：无进程可终止，校验步骤通过，目录应被删除。
	b, err := json.Marshal(leaseProc{PID: 0})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(leaseDir, "lease.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	var got proto.WSMessage
	h.n.runClear(proto.WSMessage{
		Type: proto.WSReclaimClear, Op: "clear", LeaseID: "L1", Device: "mac1",
		Resources: []string{"echo"}, LeaseEnded: true, ReclaimID: "rcl_c1",
	}, func(msg proto.WSMessage) error {
		got = msg
		return nil
	})
	if got.Status != proto.ReclaimOK {
		t.Fatalf("clear with lease_ended status=%s err=%s, want ok", got.Status, got.Error)
	}
	if got.ReclaimID != "rcl_c1" {
		t.Fatalf("clear result reclaim_id=%q want rcl_c1", got.ReclaimID)
	}
	if cleanups := h.up.cleanupCalls(); !slices.Equal(cleanups, []string{"L1/echo"}) {
		t.Fatalf("cleanup calls=%v want [L1/echo] before completing the reclaim", cleanups)
	}
	if _, err := os.Stat(leaseDir); !os.IsNotExist(err) {
		t.Fatalf("lease dir must be removed when lease_ended=true, stat err=%v", err)
	}
}

// 补完回收的终止步骤失败（lease.json 归属无法确认）：回隔离、目录保留。
// 适配器清理在补完之前已跑（runClear 的顺序：清理→终止→删目录→健康检查）。
func TestRunClearLeaseEndedTerminateFailureQuarantines(t *testing.T) {
	dir := t.TempDir()
	h := newNodeHarness(t, dir)
	leaseDir := filepath.Join(dir, "leases", "L1")
	if err := os.MkdirAll(leaseDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(leaseDir, "private.txt"), []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(leaseProc{PID: os.Getpid(), StartTime: "0"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(leaseDir, "lease.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	var got proto.WSMessage
	h.n.runClear(proto.WSMessage{
		Type: proto.WSReclaimClear, Op: "clear", LeaseID: "L1", Device: "mac1",
		Resources: []string{"echo"}, LeaseEnded: true, ReclaimID: "rcl_c2",
	}, func(msg proto.WSMessage) error {
		got = msg
		return nil
	})
	if got.Status != proto.ReclaimQuarantine {
		t.Fatalf("clear with unconfirmable proc ownership status=%s, want quarantined", got.Status)
	}
	if got.Error == "" {
		t.Fatal("quarantined clear must explain the failure")
	}
	if cleanups := h.up.cleanupCalls(); !slices.Equal(cleanups, []string{"L1/echo"}) {
		t.Fatalf("cleanup calls=%v want [L1/echo] (adapter cleanup precedes completion)", cleanups)
	}
	if _, err := os.Stat(filepath.Join(leaseDir, "private.txt")); err != nil {
		t.Fatalf("lease dir must be preserved when termination fails: %v", err)
	}
}

// LeaseEnded=false（部分归还、租约仍有活跃资源）：带 LeaseID 也绝不删目录。
func TestRunClearWithoutLeaseEndedKeepsDirectory(t *testing.T) {
	dir := t.TempDir()
	h := newNodeHarness(t, dir)
	leaseDir := filepath.Join(dir, "leases", "L1")
	if err := os.MkdirAll(leaseDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(leaseDir, "private.txt"), []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	var got proto.WSMessage
	h.n.runClear(proto.WSMessage{
		Type: proto.WSReclaimClear, Op: "clear", LeaseID: "L1", Device: "mac1",
		Resources: []string{"echo"}, ReclaimID: "rcl_c3",
	}, func(msg proto.WSMessage) error {
		got = msg
		return nil
	})
	if got.Status != proto.ReclaimOK {
		t.Fatalf("partial clear status=%s err=%s, want ok", got.Status, got.Error)
	}
	if _, err := os.Stat(filepath.Join(leaseDir, "private.txt")); err != nil {
		t.Fatalf("lease dir must be preserved while the lease still holds resources: %v", err)
	}
}

// 补完回收终止的是 lease.json 声明的真实进程组（linux）：进程被终止、目录删除。
func TestRunClearLeaseEndedKillsLeaseProcessGroup(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("process start time probing is linux-only")
	}
	dir := t.TempDir()
	h := newNodeHarness(t, dir)
	leaseDir := filepath.Join(dir, "leases", "L1")
	if err := os.MkdirAll(leaseDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sleep", "30")
	cmd.SysProcAttr = setPgidAttr(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	start, _, ok := procStartTime(cmd.Process.Pid)
	if !ok {
		t.Fatal("cannot read child start time")
	}
	b, err := json.Marshal(leaseProc{PID: cmd.Process.Pid, StartTime: start})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(leaseDir, "lease.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	var got proto.WSMessage
	h.n.runClear(proto.WSMessage{
		Type: proto.WSReclaimClear, Op: "clear", LeaseID: "L1", Device: "mac1",
		Resources: []string{"echo"}, LeaseEnded: true, ReclaimID: "rcl_c4",
	}, func(msg proto.WSMessage) error {
		got = msg
		return nil
	})
	if got.Status != proto.ReclaimOK {
		t.Fatalf("clear with killable process status=%s err=%s, want ok", got.Status, got.Error)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("child exited cleanly, want killed by signal")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("child process survived clear completion")
	}
	if _, err := os.Stat(leaseDir); !os.IsNotExist(err) {
		t.Fatalf("lease dir must be removed after clear completion, stat err=%v", err)
	}
}
