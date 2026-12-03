package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// dualSessionAdapter 同时实现 SessionCleaner 与 SessionClearer，模拟 WebBridge
// 这类双入口适配器；分开记录两种清理的调用序列并各自注错。
type dualSessionAdapter struct {
	mu           sync.Mutex
	cleanupErr   error
	clearErr     error
	cleanupCalls []string
	clearCalls   []string
}

func (d *dualSessionAdapter) Invoke(tool string, params []byte) ([]byte, error) {
	return []byte(`{"tool":"` + tool + `"}`), nil
}

func (d *dualSessionAdapter) CleanupSession(leaseID, resource string) error {
	d.mu.Lock()
	d.cleanupCalls = append(d.cleanupCalls, leaseID+"/"+resource)
	err := d.cleanupErr
	d.mu.Unlock()
	return err
}

func (d *dualSessionAdapter) ClearSession(leaseID, resource string) error {
	d.mu.Lock()
	d.clearCalls = append(d.clearCalls, leaseID+"/"+resource)
	err := d.clearErr
	d.mu.Unlock()
	return err
}

func (d *dualSessionAdapter) Health() error { return nil }

func (d *dualSessionAdapter) cleanupLog() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.cleanupCalls...)
}

func (d *dualSessionAdapter) clearLog() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.clearCalls...)
}

// #487 回归：自动 revalidate 必须走完整 CleanupSession 证明，绝不走管理员
// 专用的 ClearSession 历史豁免。CleanupSession 失败时保持隔离；改回
// clearResource 分派会让 ClearSession（nil）静默放行，本测试变红。
func TestClearRevalidateForcesCleanupSession(t *testing.T) {
	h := newNodeHarness(t, t.TempDir())
	dual := &dualSessionAdapter{cleanupErr: errors.New("session reset evidence missing")}
	h.n.inv["echo"] = dual
	var got proto.WSMessage
	h.n.runClear(proto.WSMessage{
		Type: proto.WSReclaimClear, Op: proto.ReclaimRevalidate, LeaseID: "L1", Device: "mac1",
		Resources: []string{"echo"}, ReclaimID: "rcl_reval",
	}, func(msg proto.WSMessage) error {
		got = msg
		return nil
	})
	// clear 的整体 Status 只反映批次级步骤；适配器清理失败记在逐资源
	// verdict 与 FailedResources（同 TestRunClearMissingInvokerFailsClosed 口径）。
	if len(got.ResourceVerdicts) != 1 || got.ResourceVerdicts[0].FailedStep != proto.ReclaimStepAdapterCleanup ||
		got.ResourceVerdicts[0].Clean != proto.CleanUnknown || got.ResourceVerdicts[0].Ready {
		t.Fatalf("revalidate verdicts=%+v, want adapter-cleanup unknown and not ready", got.ResourceVerdicts)
	}
	if len(got.FailedResources) != 1 || got.FailedResources[0] != "echo" || got.Error == "" {
		t.Fatalf("revalidate failed_resources=%v error=%q, want [echo] with reason", got.FailedResources, got.Error)
	}
	if log := dual.cleanupLog(); !slices.Equal(log, []string{"L1/echo"}) {
		t.Fatalf("cleanup calls=%v want [L1/echo]", log)
	}
	if log := dual.clearLog(); len(log) != 0 {
		t.Fatalf("revalidate must never call ClearSession, got %v", log)
	}
}

// #487 回归：显式人工 clear 仍走管理员确认后的 ClearSession 豁免入口，
// 即使 CleanupSession 会失败也能正常解除隔离。
func TestExplicitClearKeepsClearSession(t *testing.T) {
	h := newNodeHarness(t, t.TempDir())
	dual := &dualSessionAdapter{cleanupErr: errors.New("cleanup would fail")}
	h.n.inv["echo"] = dual
	var got proto.WSMessage
	h.n.runClear(proto.WSMessage{
		Type: proto.WSReclaimClear, Op: "clear", LeaseID: "L1", Device: "mac1",
		Resources: []string{"echo"}, ReclaimID: "rcl_explicit",
	}, func(msg proto.WSMessage) error {
		got = msg
		return nil
	})
	if got.Status != proto.ReclaimOK {
		t.Fatalf("explicit clear status=%s err=%s, want ok", got.Status, got.Error)
	}
	if log := dual.clearLog(); !slices.Equal(log, []string{"L1/echo"}) {
		t.Fatalf("clear calls=%v want [L1/echo]", log)
	}
	if log := dual.cleanupLog(); len(log) != 0 {
		t.Fatalf("explicit clear must not run CleanupSession, got %v", log)
	}
}

// #487 回归：clearResult 必须拦截存在匹配在途调用的 clear。runReclaim 因
// inflight 超时隔离退出后，慢调用仍在 n.inflight 中；此时 clear 不得宣告
// CleanProven，也不得泄漏 reclaimActive——在途调用返回后重试成功。
func TestClearBlocksOnMatchingInflightCall(t *testing.T) {
	for _, op := range []string{"clear", proto.ReclaimRevalidate} {
		t.Run(op, func(t *testing.T) {
			dir := t.TempDir()
			h := newNodeHarness(t, dir)
			leaseDir := filepath.Join(dir, "leases", "L1")
			if err := os.MkdirAll(leaseDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(leaseDir, "private.txt"), []byte("private"), 0o600); err != nil {
				t.Fatal(err)
			}
			_, cancelCall := context.WithCancelCause(context.Background())
			defer cancelCall(nil)
			h.n.opsMu.Lock()
			h.n.inflight["d_slow"] = &inflightCall{
				dispatchID: "d_slow", leaseID: "L1", resource: "echo", tool: "navigate",
				started: true, cancel: cancelCall, done: make(chan struct{}),
			}
			h.n.opsMu.Unlock()
			var got proto.WSMessage
			h.n.runClear(proto.WSMessage{
				Type: proto.WSReclaimClear, Op: op, LeaseID: "L1", Device: "mac1",
				Resources: []string{"echo"}, LeaseEnded: true, ReclaimID: "rcl_blocked",
			}, func(msg proto.WSMessage) error {
				got = msg
				return nil
			})
			if got.Status != proto.ReclaimQuarantine || got.Error != errInflightReclaim.Error() {
				t.Fatalf("clear with inflight call status=%s error=%q, want quarantined %q", got.Status, got.Error, errInflightReclaim.Error())
			}
			if len(got.ResourceVerdicts) != 1 || got.ResourceVerdicts[0].FailedStep != proto.ReclaimStepInflight ||
				got.ResourceVerdicts[0].Clean != proto.CleanUnknown {
				t.Fatalf("clear verdicts=%+v, want inflight unknown", got.ResourceVerdicts)
			}
			if calls := h.up.cleanupCalls(); len(calls) != 0 {
				t.Fatalf("blocked clear must not touch the adapter, cleanup calls=%v", calls)
			}
			if _, err := os.Stat(filepath.Join(leaseDir, "private.txt")); err != nil {
				t.Fatalf("blocked clear must not delete the lease dir: %v", err)
			}
			// 不泄漏 reclaimActive：在途调用返回后同一 clear 重试成功。
			h.n.finishInflight("d_slow")
			var retry proto.WSMessage
			h.n.runClear(proto.WSMessage{
				Type: proto.WSReclaimClear, Op: op, LeaseID: "L1", Device: "mac1",
				Resources: []string{"echo"}, LeaseEnded: true, ReclaimID: "rcl_retry",
			}, func(msg proto.WSMessage) error {
				retry = msg
				return nil
			})
			if retry.Status != proto.ReclaimOK {
				t.Fatalf("clear retry after inflight returned status=%s err=%s, want ok", retry.Status, retry.Error)
			}
			if _, err := os.Stat(leaseDir); !os.IsNotExist(err) {
				t.Fatalf("retrying clear must complete the reclaim, stat err=%v", err)
			}
		})
	}
}

// #487 回归：在途拦截只匹配同一清理范围——其他租约的伴生调用与部分清理
// 下其他资源的在途调用不误伤；同租约伴生调用与全量结束清理下的同租约
// 其他资源在途调用必须阻塞。
func TestClearInflightGuardScoping(t *testing.T) {
	insertInflight := func(t *testing.T, h *nodeHarness, dispatchID, leaseID, resource string) {
		t.Helper()
		h.n.opsMu.Lock()
		h.n.inflight[dispatchID] = &inflightCall{
			dispatchID: dispatchID, leaseID: leaseID, resource: resource, tool: "hold",
			started: true, done: make(chan struct{}),
		}
		h.n.opsMu.Unlock()
	}
	t.Run("companion call from another lease does not block", func(t *testing.T) {
		h := newNodeHarness(t, t.TempDir())
		h.n.inv["fs"] = h.up
		insertInflight(t, h, "d_l2_fs", "L2", "fs")
		var got proto.WSMessage
		h.n.runClear(proto.WSMessage{
			Type: proto.WSReclaimClear, Op: "clear", LeaseID: "L1", Device: "mac1",
			Resources: []string{"fs"}, ReclaimID: "rcl_fs_l2",
		}, func(msg proto.WSMessage) error {
			got = msg
			return nil
		})
		if got.Status != proto.ReclaimOK {
			t.Fatalf("clear of fs blocked by another lease's companion call: %+v", got)
		}
		if got := h.up.cleanupCalls(); !slices.Equal(got, []string{"L1/fs"}) {
			t.Fatalf("cleanup calls=%v want [L1/fs]", got)
		}
	})
	t.Run("companion call from same lease blocks", func(t *testing.T) {
		h := newNodeHarness(t, t.TempDir())
		h.n.inv["fs"] = h.up
		insertInflight(t, h, "d_l1_fs", "L1", "fs")
		var got proto.WSMessage
		h.n.runClear(proto.WSMessage{
			Type: proto.WSReclaimClear, Op: "clear", LeaseID: "L1", Device: "mac1",
			Resources: []string{"fs"}, ReclaimID: "rcl_fs_l1",
		}, func(msg proto.WSMessage) error {
			got = msg
			return nil
		})
		if got.Status != proto.ReclaimQuarantine || got.Error != errInflightReclaim.Error() ||
			len(got.ResourceVerdicts) != 1 || got.ResourceVerdicts[0].FailedStep != proto.ReclaimStepInflight {
			t.Fatalf("clear of fs with same-lease companion call=%+v, want inflight quarantine", got)
		}
		if got := h.up.cleanupCalls(); len(got) != 0 {
			t.Fatalf("blocked clear must not touch the adapter, cleanup calls=%v", got)
		}
	})
	t.Run("partial clear ignores other-resource inflight", func(t *testing.T) {
		h := newNodeHarness(t, t.TempDir())
		insertInflight(t, h, "d_l1_exec", "L1", "exec")
		var got proto.WSMessage
		h.n.runClear(proto.WSMessage{
			Type: proto.WSReclaimClear, Op: "clear", LeaseID: "L1", Device: "mac1",
			Resources: []string{"echo"}, ReclaimID: "rcl_partial",
		}, func(msg proto.WSMessage) error {
			got = msg
			return nil
		})
		if got.Status != proto.ReclaimOK {
			t.Fatalf("partial clear of echo blocked by inflight on exec: %+v", got)
		}
		if got := h.up.cleanupCalls(); !slices.Equal(got, []string{"L1/echo"}) {
			t.Fatalf("cleanup calls=%v want [L1/echo]", got)
		}
	})
	t.Run("lease-ended clear blocks on same-lease inflight of another resource", func(t *testing.T) {
		h := newNodeHarness(t, t.TempDir())
		insertInflight(t, h, "d_l1_exec", "L1", "exec")
		var got proto.WSMessage
		h.n.runClear(proto.WSMessage{
			Type: proto.WSReclaimClear, Op: "clear", LeaseID: "L1", Device: "mac1",
			Resources: []string{"echo"}, LeaseEnded: true, ReclaimID: "rcl_ended",
		}, func(msg proto.WSMessage) error {
			got = msg
			return nil
		})
		if got.Status != proto.ReclaimQuarantine || got.Error != errInflightReclaim.Error() ||
			len(got.ResourceVerdicts) != 1 || got.ResourceVerdicts[0].FailedStep != proto.ReclaimStepInflight {
			t.Fatalf("lease-ended clear with same-lease inflight on exec=%+v, want inflight quarantine", got)
		}
	})
}

// #487 回归：clearSteps 执行期间，同租约同资源的新调用被 leaseStartError
// 以 LEASE_EXPIRED 拒绝（清理窗口的准入封锁）。
func TestClearWindowBlocksConcurrentCallStart(t *testing.T) {
	h := newNodeHarness(t, t.TempDir())
	h.n.cfg.DrainTimeout = 5 * time.Second
	h.n.cfg.AbortGrace = 5 * time.Second
	h.grant("L1", "echo", 0, 1)
	entered := make(chan struct{})
	release := make(chan struct{})
	h.up.mu.Lock()
	h.up.cleanupProbe = func(leaseID, resource string) error {
		close(entered)
		<-release
		return nil
	}
	h.up.mu.Unlock()
	done := make(chan proto.WSMessage, 1)
	go h.n.runClear(proto.WSMessage{
		Type: proto.WSReclaimClear, Op: "clear", LeaseID: "L1", Device: "mac1",
		Resources: []string{"echo"}, ReclaimID: "rcl_window",
	}, func(msg proto.WSMessage) error {
		done <- msg
		return nil
	})
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("clear did not reach the adapter cleanup step")
	}
	res := h.call("c_window", "L1", "hold")
	if res.Status != proto.CallFailed || !errorCodeMatches(res.Error, proto.LEASE_EXPIRED) {
		t.Fatalf("call during clear window = %s %s, want LEASE_EXPIRED failure", res.Status, res.Error)
	}
	close(release)
	select {
	case msg := <-done:
		if msg.Status != proto.ReclaimOK {
			t.Fatalf("clear status=%s err=%s, want ok", msg.Status, msg.Error)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("clear did not finish after the probe was released")
	}
}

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
	// 清理执行时目录必须仍在（runClear 顺序：适配器清理→终止进程→删目录）。
	h.up.mu.Lock()
	h.up.cleanupProbe = func(leaseID, resource string) error {
		if _, err := os.Stat(leaseDir); err != nil {
			return fmt.Errorf("lease dir missing during adapter cleanup: %w", err)
		}
		return nil
	}
	h.up.mu.Unlock()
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

// reclaim-order-adapter-cleanup-before-remove：全量回收顺序必须保持基线行为
// ——终止归属进程 → 适配器清理 → 删租约目录。适配器清理执行时租约目录必须
// 仍存在：Windows 上 exec Job 里的进程工作目录就在租约目录，Job 关闭（清理）
// 前删目录必然失败。提前删目录（回归）会让探针在清理时报目录缺失、资源
// 带 failed_resources，必须红。
func TestReclaimRunsAdapterCleanupBeforeRemovingLeaseDir(t *testing.T) {
	dir := t.TempDir()
	h := newNodeHarness(t, dir)
	h.grant("L1", "echo", 0, 1)
	leaseDir := filepath.Join(dir, "leases", "L1")
	if err := os.MkdirAll(leaseDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(leaseDir, "workdir.txt"), []byte("held by upstream"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.up.mu.Lock()
	h.up.cleanupProbe = func(leaseID, resource string) error {
		if _, err := os.Stat(leaseDir); err != nil {
			return fmt.Errorf("lease dir missing during adapter cleanup: %w", err)
		}
		return nil
	}
	h.up.mu.Unlock()

	res := h.runReclaim("L1", nil, proto.ReclaimExpired)
	if res.Status != proto.ReclaimOK {
		t.Fatalf("reclaim status=%s err=%s, want ok", res.Status, res.Error)
	}
	if got := res.FailedResources; len(got) != 0 {
		t.Fatalf("adapter cleanup must run while the lease dir still exists, failed_resources=%v", got)
	}
	if got := h.up.cleanupCalls(); !slices.Equal(got, []string{"L1/echo"}) {
		t.Fatalf("cleanup calls=%v want [L1/echo]", got)
	}
	if _, err := os.Stat(leaseDir); !os.IsNotExist(err) {
		t.Fatalf("lease dir must be removed after the full reclaim, stat err=%v", err)
	}
}

func TestRunClearMissingInvokerFailsClosed(t *testing.T) {
	h := newNodeHarness(t, t.TempDir())
	delete(h.n.inv, "echo")
	var got proto.WSMessage
	h.n.runClear(proto.WSMessage{
		Type: proto.WSReclaimClear, Op: "clear", LeaseID: "L1", Device: "mac1",
		Resources: []string{"echo"},
	}, func(msg proto.WSMessage) error {
		got = msg
		return nil
	})
	if len(got.ResourceVerdicts) != 1 || got.ResourceVerdicts[0].Clean != proto.CleanUnknown ||
		got.ResourceVerdicts[0].FailedStep != proto.ReclaimStepAdapterCleanup {
		t.Fatalf("clear verdicts=%+v, want unknown adapter-cleanup failure", got.ResourceVerdicts)
	}
	if len(got.FailedResources) != 1 || got.FailedResources[0] != "echo" {
		t.Fatalf("clear failed resources=%v, want [echo] for quarantine", got.FailedResources)
	}
	if !strings.Contains(got.Error, "no adapter registered for cleanup of echo") {
		t.Fatalf("clear error=%q, want missing-invoker reason", got.Error)
	}
}
