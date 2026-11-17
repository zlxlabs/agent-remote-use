package node

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	execdecl "github.com/zlxlabs/agent-remote-use/adapter/exec/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

type blockingExecProcess struct {
	started chan int
}

func newBlockingExecNode(t *testing.T, dir string, drain, grace time.Duration) (*Node, *blockingExecProcess) {
	t.Helper()
	inv := &blockingExecProcess{started: make(chan int, 1)}
	n, err := New(Config{
		GatewayURL:   "http://127.0.0.1:1",
		Token:        "t",
		Device:       "mac1",
		DataDir:      dir,
		AllowExec:    true,
		Adapters:     map[string]Invoker{execResource: inv},
		Decls:        []proto.AdapterDecl{execdecl.Declaration},
		DrainTimeout: drain,
		AbortGrace:   grace,
	})
	if err != nil {
		t.Fatal(err)
	}
	return n, inv
}

func (b *blockingExecProcess) Invoke(_ string, params []byte) ([]byte, error) {
	var call struct {
		LeaseDir string `json:"lease_dir"`
	}
	if err := json.Unmarshal(params, &call); err != nil {
		return nil, err
	}
	cmd := exec.Command("sleep", "60")
	cmd.SysProcAttr = setPgidAttr(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	start, running, ok := procStartTime(cmd.Process.Pid)
	if !ok || !running {
		return nil, os.ErrProcessDone
	}
	bts, err := json.Marshal(leaseProc{PID: cmd.Process.Pid, StartTime: start})
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(call.LeaseDir, 0o700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(call.LeaseDir, "lease.json"), bts, 0o600); err != nil {
		return nil, err
	}
	b.started <- cmd.Process.Pid
	_ = cmd.Wait()
	return []byte(`{"terminated":true}`), nil
}

// exec 在途回收验收：改坏 runReclaim 的 exec 专用终止与等待分支会隔离资源，
// 或让 sleep 子进程仍存活；测试真实检查 lease.json 归属的进程组被终止。
func TestReclaimTerminatesInflightExecBeforeQuarantining(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("lease process start-time ownership is tested on linux")
	}
	dir := t.TempDir()
	n, inv := newBlockingExecNode(t, dir, 20*time.Millisecond, 2*time.Second)
	n.applyLease(proto.WSMessage{Type: proto.WSLeaseUpdate, Op: "grant", Lease: &proto.LeaseWire{
		ID: "L_exec", Device: "mac1", Resources: []string{"desktop:agent-desktop", execResource},
	}})
	callDone := make(chan proto.WSMessage, 1)
	go func() {
		callDone <- n.handleCall(proto.WSMessage{
			Type: "call", CallID: "c_exec", DispatchID: "d_exec", LeaseID: "L_exec",
			Device: "mac1", Resource: execResource, Tool: "exec",
			Params: json.RawMessage(`{"argv":["sleep","60"],"timeout_seconds":120}`),
		})
	}()
	pid := 0
	select {
	case pid = <-inv.started:
	case <-time.After(10 * time.Second):
		t.Fatal("exec process did not start")
	}
	t.Cleanup(func() {
		if pid > 0 {
			_ = killProcessGroup(pid)
		}
	})

	reclaimDone := make(chan proto.WSMessage, 1)
	go n.runReclaim(proto.WSMessage{
		Type: proto.WSReclaim, LeaseID: "L_exec", Device: "mac1",
		LeaseResources: []string{"desktop:agent-desktop", execResource}, Reason: proto.ReclaimRelease,
	}, func(msg proto.WSMessage) error {
		reclaimDone <- msg
		return nil
	})
	select {
	case result := <-reclaimDone:
		if result.Status != proto.ReclaimOK {
			t.Fatalf("exec reclaim status=%s failed=%v error=%s, want ok", result.Status, result.FailedResources, result.Error)
		}
		if len(result.FailedResources) != 0 {
			t.Fatalf("exec reclaim failed resources=%v, want none", result.FailedResources)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("reclaim did not finish after terminating inflight exec")
	}
	select {
	case call := <-callDone:
		if call.Status != proto.CallSucceeded || call.DispatchID != "d_exec" {
			t.Fatalf("exec call result=%+v, want completed d_exec success", call)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("exec call did not return after its process group was terminated")
	}
	if _, running, ok := procStartTime(pid); !ok || running {
		t.Fatalf("exec process pid=%d still running after successful reclaim (probe ok=%t)", pid, ok)
	}
}

// 改坏 ReclaimStepInflight 的后台等待、runClear 共用清理或 WS producer 会红；
// payload 字节断言锁死节点实际发出的自愈通知形状。
func TestReclaimInflightReturnCleansAndSendsSelfHealFrame(t *testing.T) {
	h := newNodeHarness(t, t.TempDir())
	h.n.cfg.DrainTimeout = 10 * time.Millisecond
	h.n.cfg.AbortGrace = 10 * time.Millisecond
	h.grant("L1", "echo", 0, 1)
	h.up.mu.Lock()
	h.up.hold = make(chan struct{})
	h.up.enter = make(chan struct{}, 1)
	h.up.mu.Unlock()
	callDone := make(chan proto.WSMessage, 1)
	go func() { callDone <- h.call("c_heal", "L1", "hold") }()
	select {
	case <-h.up.enter:
	case <-time.After(10 * time.Second):
		t.Fatal("inflight call did not enter fake upstream")
	}

	replies := make(chan proto.WSMessage, 2)
	go h.n.runReclaim(proto.WSMessage{
		Type: proto.WSReclaim, LeaseID: "L1", Device: "mac1",
		LeaseResources: []string{"echo"}, Reason: proto.ReclaimRelease,
	}, func(msg proto.WSMessage) error {
		replies <- msg
		return nil
	})
	var quarantined proto.WSMessage
	select {
	case quarantined = <-replies:
	case <-time.After(10 * time.Second):
		t.Fatal("reclaim did not report inflight quarantine")
	}
	if quarantined.Status != proto.ReclaimQuarantine || len(quarantined.ResourceVerdicts) != 1 ||
		quarantined.ResourceVerdicts[0].FailedStep != proto.ReclaimStepInflight {
		t.Fatalf("initial result=%+v, want inflight quarantine", quarantined)
	}
	h.up.releaseHold()
	select {
	case <-callDone:
	case <-time.After(10 * time.Second):
		t.Fatal("inflight call did not return")
	}
	var healed proto.WSMessage
	select {
	case healed = <-replies:
	case <-time.After(10 * time.Second):
		t.Fatal("node did not report successful self-heal")
	}
	payload, err := json.Marshal(healed)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"type":"reclaim_healed","device":"mac1","boot_id":"` + h.n.bootID + `","lease_id":"L1","resources":["echo"],"original_reason":"inflight: inflight calls did not return during reclaim"}`
	if string(payload) != want {
		t.Fatalf("self-heal producer payload=%s want=%s", payload, want)
	}
	if got := h.up.cleanupCalls(); len(got) != 1 || got[0] != "L1/echo" {
		t.Fatalf("self-heal cleanup calls=%v want [L1/echo]", got)
	}
}

// 清理结果存在任一步失败时，cleanInflightReclaim 必须拒绝生成 healed 消息；
// 改坏 AdapterCleanup verdict 检查会把隔离资源误报为空闲。
func TestCleanInflightReclaimCleanupFailureDoesNotHeal(t *testing.T) {
	h := newNodeHarness(t, t.TempDir())
	h.up.mu.Lock()
	h.up.cleanupErrors = map[string]error{"echo": errors.New("cleanup failed")}
	h.up.mu.Unlock()
	done := make(chan struct{})
	close(done)
	result, healed, ok := h.n.cleanInflightReclaim("L1", []*inflightCall{{done: done}}, []string{"echo"},
		proto.ReclaimStepInflight+": inflight calls did not return during reclaim")
	if ok || healed.Type != "" {
		t.Fatalf("cleanup failure returned heal=%t frame=%+v, want no healed frame", ok, healed)
	}
	if len(result.ResourceVerdicts) != 1 || result.ResourceVerdicts[0].FailedStep != proto.ReclaimStepAdapterCleanup {
		t.Fatalf("cleanup failure verdicts=%+v want adapter_cleanup failure", result.ResourceVerdicts)
	}
}

// 归属校验启动时间不匹配时，exec 专用分支不得杀进程或清除隔离证据。
func TestInflightExecOwnershipMismatchKeepsQuarantine(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("lease process start-time ownership is tested on linux")
	}
	dir := t.TempDir()
	n, inv := newBlockingExecNode(t, dir, 10*time.Millisecond, 20*time.Millisecond)
	n.applyLease(proto.WSMessage{Type: proto.WSLeaseUpdate, Op: "grant", Lease: &proto.LeaseWire{
		ID: "L_exec_mismatch", Device: "mac1", Resources: []string{"desktop:agent-desktop", execResource},
	}})
	callDone := make(chan proto.WSMessage, 1)
	go func() {
		callDone <- n.handleCall(proto.WSMessage{
			Type: "call", CallID: "c_exec_mismatch", DispatchID: "d_exec_mismatch", LeaseID: "L_exec_mismatch",
			Device: "mac1", Resource: execResource, Tool: "exec",
			Params: json.RawMessage(`{"argv":["sleep","60"],"timeout_seconds":120}`),
		})
	}()
	pid := 0
	select {
	case pid = <-inv.started:
	case <-time.After(10 * time.Second):
		t.Fatal("exec process did not start")
	}
	t.Cleanup(func() {
		if pid > 0 {
			_ = killProcessGroup(pid)
		}
	})
	leasePath := filepath.Join(dir, "leases", "L_exec_mismatch", "lease.json")
	b, err := json.Marshal(leaseProc{PID: pid, StartTime: "mismatched-start-time"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(leasePath, b, 0o600); err != nil {
		t.Fatal(err)
	}
	result := make(chan proto.WSMessage, 1)
	go n.runReclaim(proto.WSMessage{
		Type: proto.WSReclaim, LeaseID: "L_exec_mismatch", Device: "mac1",
		LeaseResources: []string{"desktop:agent-desktop", execResource}, Reason: proto.ReclaimRelease,
	}, func(msg proto.WSMessage) error {
		result <- msg
		return nil
	})
	select {
	case got := <-result:
		if got.Status != proto.ReclaimQuarantine || len(got.ResourceVerdicts) != 2 ||
			got.ResourceVerdicts[0].FailedStep != proto.ReclaimStepProcs {
			t.Fatalf("ownership mismatch result=%+v, want procs quarantine", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("reclaim did not return on ownership mismatch")
	}
	if _, running, ok := procStartTime(pid); !ok || !running {
		t.Fatalf("exec pid=%d must remain alive when start time does not match (probe ok=%t)", pid, ok)
	}
	if err := killProcessGroup(pid); err != nil {
		t.Fatal(err)
	}
	select {
	case <-callDone:
	case <-time.After(10 * time.Second):
		t.Fatal("exec call did not return after test cleanup killed its process")
	}
}

// Process 归属或健康检查失败也必须阻止自愈通知；否则未完成的 LeaseEnded 清理会释放隔离。
func TestCleanInflightReclaimRejectsProcessAndHealthFailures(t *testing.T) {
	t.Run("process ownership", func(t *testing.T) {
		dir := t.TempDir()
		h := newNodeHarness(t, dir)
		leaseDir := filepath.Join(dir, "leases", "L1")
		if err := os.MkdirAll(leaseDir, 0o700); err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(leaseProc{PID: os.Getpid(), StartTime: "wrong"})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(leaseDir, "lease.json"), b, 0o600); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		close(done)
		result, healed, ok := h.n.cleanInflightReclaim("L1", []*inflightCall{{done: done}}, []string{"echo"},
			proto.ReclaimStepInflight+": inflight calls did not return during reclaim")
		if ok || healed.Type != "" || result.Status != proto.ReclaimQuarantine ||
			result.ResourceVerdicts[0].FailedStep != proto.ReclaimStepProcs {
			t.Fatalf("process ownership failure result=%+v healed=%+v ok=%t", result, healed, ok)
		}
	})
	t.Run("health check", func(t *testing.T) {
		h := newNodeHarness(t, t.TempDir())
		h.up.mu.Lock()
		h.up.healthErr = errors.New("health failed")
		h.up.mu.Unlock()
		done := make(chan struct{})
		close(done)
		result, healed, ok := h.n.cleanInflightReclaim("L1", []*inflightCall{{done: done}}, []string{"echo"},
			proto.ReclaimStepInflight+": inflight calls did not return during reclaim")
		if ok || healed.Type != "" || len(result.ResourceVerdicts) != 1 ||
			result.ResourceVerdicts[0].FailedStep != proto.ReclaimStepHealth {
			t.Fatalf("health failure result=%+v healed=%+v ok=%t", result, healed, ok)
		}
	})
}

// 混入非 exec 在途调用时仍走改动前 abortPending 判定，不得执行 exec 专用进程组终止。
func TestMixedInflightExecAndNonExecStillQuarantines(t *testing.T) {
	h := newNodeHarness(t, t.TempDir())
	h.n.cfg.DrainTimeout = 10 * time.Millisecond
	h.n.cfg.AbortGrace = 10 * time.Millisecond
	h.grant("L_mixed", "echo", 0, 1)
	h.n.mu.Lock()
	entry := h.n.leases["L_mixed"]
	entry.wire.Resources = append(entry.wire.Resources, execResource)
	h.n.mu.Unlock()
	execDone := make(chan struct{})
	echoDone := make(chan struct{})
	h.n.opsMu.Lock()
	h.n.inflight["d_exec_mixed"] = &inflightCall{dispatchID: "d_exec_mixed", leaseID: "L_mixed", resource: execResource, tool: "exec", started: true, done: execDone}
	h.n.inflight["d_echo_mixed"] = &inflightCall{dispatchID: "d_echo_mixed", leaseID: "L_mixed", resource: "echo", tool: "hold", started: true, done: echoDone}
	h.n.opsMu.Unlock()
	result := h.runReclaim("L_mixed", nil, proto.ReclaimRelease)
	if result.Status != proto.ReclaimQuarantine || result.Error != "inflight calls did not return during reclaim" {
		t.Fatalf("mixed inflight reclaim=%+v, want existing inflight quarantine", result)
	}
	close(execDone)
	close(echoDone)
}
