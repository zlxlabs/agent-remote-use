package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zlxlabs/agent-remote-use/adapter/desktop"
	execadapter "github.com/zlxlabs/agent-remote-use/adapter/exec"
	execdecl "github.com/zlxlabs/agent-remote-use/adapter/exec/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

type blockingExecProcess struct {
	started chan int
	mu      sync.Mutex
	pid     int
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
		Adapters:     map[string]Invoker{execResource: inv, "desktop:agent-desktop": desktop.New(desktop.Config{})},
		Probe:        &Probe{DesktopHealth: func() error { return nil }},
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
	b.mu.Lock()
	b.pid = cmd.Process.Pid
	b.mu.Unlock()
	b.started <- cmd.Process.Pid
	_ = cmd.Wait()
	return []byte(`{"terminated":true}`), nil
}

// CleanupSession 模拟 exec 适配器按内存中的进程记录终止本租约进程树，
// 不读 lease.json；进程未登记时幂等返回。
func (b *blockingExecProcess) CleanupSession(_, _ string) error {
	b.mu.Lock()
	pid := b.pid
	b.mu.Unlock()
	if pid <= 0 {
		return nil
	}
	return killProcessGroup(pid)
}

// exec 在途回收验收：改坏 runReclaim 的 exec 专用分支（先经 exec 适配器
// CleanupSession 终止进程树、再等在途返回）会隔离资源或让 sleep 子进程
// 仍存活；fake 适配器写 lease.json（Linux 真实形态），尾段 terminateLeaseProcs
// 读到已退出进程视为无残留。
func TestReclaimTerminatesInflightExecBeforeQuarantining(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("lease process start-time ownership is tested on linux")
	}
	dir := t.TempDir()
	n, inv := newBlockingExecNode(t, dir, 20*time.Millisecond, 2*time.Second)
	n.applyLease(proto.WSMessage{Type: proto.WSLeaseUpdate, Op: "grant", Lease: &proto.LeaseWire{
		ID: "L_exec", Device: "mac1", Resources: []string{"desktop:agent-desktop", execResource}, RemainingMillis: 60_000, Seq: 1,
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
	h.grant("L1", "echo", 60, 1)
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
	want := `{"type":"reclaim_healed","device":"mac1","boot_id":"` + h.n.bootID + `","lease_id":"L1","resources":["echo"],"original_reason":"inflight: inflight calls did not return during reclaim","returned_dispatch_ids":["d_c_heal"]}`
	if string(payload) != want {
		t.Fatalf("self-heal producer payload=%s want=%s", payload, want)
	}
	if got := h.up.cleanupCalls(); len(got) != 1 || got[0] != "L1/echo" {
		t.Fatalf("self-heal cleanup calls=%v want [L1/echo]", got)
	}
}

// 部分归还自愈不能动仍持有资源的文件和进程，即使断连清空了租约缓存；
// 整租回收仍须补完这两步。
func TestInflightReclaimHealRespectsRemainingLeaseResources(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("needs a Linux process group with a persisted ownership record")
	}
	for _, tc := range []struct {
		name             string
		partial          bool
		disconnect       bool
		wantResources    string
		wantCleanupCalls []string
	}{
		{"partial release", true, false, `["echo"]`, []string{"L1/echo"}},
		{"full release", false, false, `["echo","exec"]`, []string{"L1/echo", "L1/exec"}},
		{"partial release after disconnect", true, true, `["echo"]`, []string{"L1/echo"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			h := newNodeHarness(t, dir)
			h.n.inv[execResource] = h.up
			h.n.cfg.AbortGrace = 5 * time.Second
			leaseResources := []string{"echo", execResource}
			h.n.applyLease(proto.WSMessage{Type: proto.WSLeaseUpdate, Op: "grant", Lease: &proto.LeaseWire{
				ID: "L1", Device: "mac1", Resources: leaseResources, RemainingMillis: 60_000, Seq: 1,
			}})

			// cat 由管道阻塞，不靠睡眠保活；部分归还后仍应能经 EOF 正常退出。
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "cat")
			cmd.SysProcAttr = setPgidAttr(cmd)
			stdin, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if cmd.ProcessState == nil {
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
				}
			}()
			start, running, ok := procStartTime(cmd.Process.Pid)
			if !ok || !running {
				t.Fatal("cannot establish process ownership for reclaim fixture")
			}
			leaseDir := filepath.Join(dir, "leases", "L1")
			if err := os.MkdirAll(leaseDir, 0o700); err != nil {
				t.Fatal(err)
			}
			// 沿用节点真实消费的历史 lease.json 形态，PID 和启动时间取自真实子进程。
			record, err := json.Marshal(leaseProc{PID: cmd.Process.Pid, StartTime: start})
			if err != nil {
				t.Fatal(err)
			}
			files := map[string][]byte{"lease.json": record, "exec-state": []byte("still held")}
			for name, b := range files {
				if err := os.WriteFile(filepath.Join(leaseDir, name), b, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			assertFilesIntact := func(t *testing.T) {
				t.Helper()
				for name, want := range files {
					if b, err := os.ReadFile(filepath.Join(leaseDir, name)); err != nil || !bytes.Equal(b, want) {
						t.Errorf("lease file %s changed: got %q, err=%v; want %q", name, b, err, want)
					}
				}
			}

			synctest.Test(t, func(t *testing.T) {
				h.up.hold = make(chan struct{})
				h.up.enter = make(chan struct{}, 1)
				defer h.up.releaseHold()
				go h.call("c_heal", "L1", "hold")
				synctest.Wait()
				if len(h.up.enter) != 1 {
					t.Fatal("call did not enter the blocking upstream")
				}
				msg := proto.WSMessage{Type: proto.WSReclaim, LeaseID: "L1", Device: "mac1",
					LeaseResources: leaseResources, Reason: proto.ReclaimRelease}
				if tc.partial {
					msg.Resources = []string{"echo"}
				}
				var replies [][]byte
				h.n.runReclaim(msg, func(msg proto.WSMessage) error {
					payload, err := marshalWSMessage(msg)
					if err == nil {
						replies = append(replies, payload)
					}
					return err
				})
				synctest.Wait()
				if len(replies) != 1 {
					t.Fatalf("while call is blocked got %d frames, want only reclaim_result", len(replies))
				}
				var quarantine proto.WSMessage
				if err := json.Unmarshal(replies[0], &quarantine); err != nil {
					t.Fatal(err)
				}
				if quarantine.Type != proto.WSReclaimResult || quarantine.Status != proto.ReclaimQuarantine ||
					len(quarantine.ResourceVerdicts) == 0 || quarantine.ResourceVerdicts[0].Resource != "echo" ||
					quarantine.ResourceVerdicts[0].FailedStep != proto.ReclaimStepInflight {
					t.Fatalf("expected inflight quarantine for echo, got %s", replies[0])
				}
				assertFilesIntact(t)
				if tc.disconnect {
					// 模拟断连清空租约缓存，且尚未收到重连后的 grant。
					entry, ok := h.n.lookupLease("L1")
					if !ok || !slices.Equal(entry.wire.Resources, []string{execResource}) {
						t.Fatalf("before disconnect lease entry=%+v, want only exec still held", entry)
					}
					h.n.resetLeases()
					if _, ok := h.n.lookupLease("L1"); ok {
						t.Fatal("lease cache still contains L1 after disconnect")
					}
				}
				h.up.releaseHold()
				if !tc.partial {
					// Wait 收割真实子进程期间虚拟时钟不会前进；之后让虚拟时钟
					// 跨过 10ms 进程组轮询间隔，而不是等待真实时间。
					if err := cmd.Wait(); err == nil || cmd.ProcessState.ExitCode() != -1 || ctx.Err() != nil {
						t.Errorf("expected reclaim to kill the ended lease's process, got %v (context: %v)", err, ctx.Err())
					}
					time.Sleep(20 * time.Millisecond)
				}
				synctest.Wait()
				if len(replies) != 2 {
					t.Fatalf("after call returns got %d frames, want exactly one additional reclaim_healed", len(replies))
				}
				want := `{"type":"reclaim_healed","device":"mac1","boot_id":"` + h.n.bootID + `","lease_id":"L1","resources":` + tc.wantResources + `,"original_reason":"inflight: inflight calls did not return during reclaim","returned_dispatch_ids":["d_c_heal"]}`
				if string(replies[1]) != want {
					t.Errorf("self-heal payload=%s want=%s", replies[1], want)
				}
				if got := h.up.cleanupCalls(); !slices.Equal(got, tc.wantCleanupCalls) {
					t.Errorf("cleanup calls=%v want=%v", got, tc.wantCleanupCalls)
				}
			})
			if tc.partial {
				assertFilesIntact(t)
				if !tc.disconnect {
					entry, ok := h.n.lookupLease("L1")
					if !ok || !slices.Equal(entry.wire.Resources, []string{execResource}) {
						t.Errorf("lease entry=%+v, want only exec still held", entry)
					}
				}
				if err := stdin.Close(); err != nil {
					t.Fatal(err)
				}
				if err := cmd.Wait(); err != nil {
					t.Errorf("retained process did not survive until EOF: %v", err)
				}
				return
			}
			if _, err := os.Stat(leaseDir); !os.IsNotExist(err) {
				t.Fatalf("ended lease directory still present or inaccessible: %v", err)
			}
		})
	}
}

// #487 回归：自动 self_heal 必须强制完整 CleanupSession 证明，绝不走管理员
// 专用的 ClearSession 历史豁免。CleanupSession 失败时保持隔离且不发
// reclaim_healed；改回 clearResource 分派会让 ClearSession（nil）静默放行，
// 本测试变红。
func TestCleanInflightSelfHealForcesCleanupSession(t *testing.T) {
	h := newNodeHarness(t, t.TempDir())
	dual := &dualSessionAdapter{cleanupErr: errors.New("session reset evidence missing")}
	h.n.inv["echo"] = dual
	done := make(chan struct{})
	close(done)
	result, healed, ok := h.n.cleanInflightReclaim("L1", []*inflightCall{{done: done}}, []string{"echo"}, true,
		proto.ReclaimStepInflight+": inflight calls did not return during reclaim")
	if ok || healed.Type != "" {
		t.Fatalf("self-heal with failing cleanup returned heal=%t frame=%+v, want no healed frame", ok, healed)
	}
	if len(result.ResourceVerdicts) != 1 || result.ResourceVerdicts[0].FailedStep != proto.ReclaimStepAdapterCleanup {
		t.Fatalf("self-heal verdicts=%+v want adapter_cleanup failure", result.ResourceVerdicts)
	}
	if log := dual.cleanupLog(); !slices.Equal(log, []string{"L1/echo"}) {
		t.Fatalf("self-heal cleanup calls=%v want [L1/echo]", log)
	}
	if log := dual.clearLog(); len(log) != 0 {
		t.Fatalf("self-heal must never call ClearSession, got %v", log)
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
	result, healed, ok := h.n.cleanInflightReclaim("L1", []*inflightCall{{done: done}}, []string{"echo"}, true,
		proto.ReclaimStepInflight+": inflight calls did not return during reclaim")
	if ok || healed.Type != "" {
		t.Fatalf("cleanup failure returned heal=%t frame=%+v, want no healed frame", ok, healed)
	}
	if len(result.ResourceVerdicts) != 1 || result.ResourceVerdicts[0].FailedStep != proto.ReclaimStepAdapterCleanup {
		t.Fatalf("cleanup failure verdicts=%+v want adapter_cleanup failure", result.ResourceVerdicts)
	}
}

// 在途 exec 经适配器清理终止后，租约目录残留的过期 lease.json（如上一轮
// 调用留下的陈旧归属记录）不得把回收拖回隔离：exec 分支以适配器内存记录
// 为准，lease.json 只服务重启残留路径（进程已退出即无残留）。改坏——
// exec 分支先查 lease.json 归属、或移除 terminateLeaseProcs 对已退出
// 进程的短路——会让回收隔离，本测试变红。
func TestInflightExecStaleLeaseJSONDoesNotBlockReclaim(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("lease process start-time ownership is tested on linux")
	}
	dir := t.TempDir()
	n, inv := newBlockingExecNode(t, dir, 10*time.Millisecond, 2*time.Second)
	n.applyLease(proto.WSMessage{Type: proto.WSLeaseUpdate, Op: "grant", Lease: &proto.LeaseWire{
		ID: "L_exec_stale", Device: "mac1", Resources: []string{"desktop:agent-desktop", execResource}, RemainingMillis: 60_000, Seq: 1,
	}})
	callDone := make(chan proto.WSMessage, 1)
	go func() {
		callDone <- n.handleCall(proto.WSMessage{
			Type: "call", CallID: "c_exec_stale", DispatchID: "d_exec_stale", LeaseID: "L_exec_stale",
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
	leasePath := filepath.Join(dir, "leases", "L_exec_stale", "lease.json")
	b, err := json.Marshal(leaseProc{PID: pid, StartTime: "mismatched-start-time"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(leasePath, b, 0o600); err != nil {
		t.Fatal(err)
	}
	result := make(chan proto.WSMessage, 1)
	go n.runReclaim(proto.WSMessage{
		Type: proto.WSReclaim, LeaseID: "L_exec_stale", Device: "mac1",
		LeaseResources: []string{"desktop:agent-desktop", execResource}, Reason: proto.ReclaimRelease,
	}, func(msg proto.WSMessage) error {
		result <- msg
		return nil
	})
	select {
	case got := <-result:
		if got.Status != proto.ReclaimOK || len(got.FailedResources) != 0 {
			t.Fatalf("stale lease.json reclaim=%+v, want ok", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("reclaim did not finish with stale lease.json present")
	}
	if _, running, ok := procStartTime(pid); !ok || running {
		t.Fatalf("exec pid=%d still running after reclaim (probe ok=%t)", pid, ok)
	}
	select {
	case call := <-callDone:
		if call.Status != proto.CallSucceeded || call.DispatchID != "d_exec_stale" {
			t.Fatalf("exec call result=%+v, want d_exec_stale success", call)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("exec call did not return after its process group was terminated")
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
		result, healed, ok := h.n.cleanInflightReclaim("L1", []*inflightCall{{done: done}}, []string{"echo"}, true,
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
		result, healed, ok := h.n.cleanInflightReclaim("L1", []*inflightCall{{done: done}}, []string{"echo"}, true,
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
	h.grant("L_mixed", "echo", 60, 1)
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

// exec 清理失败必须隔离且不动在途现场（与改动前 procs 失败一致，不自愈）；
// 改坏 cleaner 错误传播（吞错继续回收）或未把失败标到 verdict 会红。
func TestReclaimExecCleanerFailureQuarantines(t *testing.T) {
	h := newNodeHarness(t, t.TempDir())
	h.n.cfg.DrainTimeout = 10 * time.Millisecond
	h.n.cfg.AbortGrace = 10 * time.Millisecond
	h.n.inv[execResource] = h.up
	h.n.applyLease(proto.WSMessage{Type: proto.WSLeaseUpdate, Op: "grant", Lease: &proto.LeaseWire{
		ID: "L_exec_fail", Device: "mac1", Resources: []string{"echo", execResource}, Seq: 1, RemainingMillis: 60_000,
	}})
	const cleanupFailure = "exec cleanup failed"
	h.up.cleanupErrors = map[string]error{execResource: errors.New(cleanupFailure)}
	conn, peer := newStatusLoopTestConns(t)
	defer conn.CloseNow()
	defer peer.CloseNow()

	// 等在途超时进入 exec 清理，但不让宿主调度延迟耗掉清理阶段的硬截止预算。
	synctest.Test(t, func(t *testing.T) {
		done := make(chan struct{})
		defer close(done)
		h.n.inflight["d_exec_fail"] = &inflightCall{dispatchID: "d_exec_fail", leaseID: "L_exec_fail", resource: execResource, tool: "exec", started: true, done: done}
		h.n.runReclaim(proto.WSMessage{
			Type: proto.WSReclaim, LeaseID: "L_exec_fail", Device: "mac1", ReclaimID: "rcl_exec_fail",
			LeaseResources: []string{"echo", execResource}, Reason: proto.ReclaimRelease,
		}, func(msg proto.WSMessage) error { return writeWS(conn, msg) })
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var result proto.WSMessage
	if err := readWS(ctx, peer, &result); err != nil {
		t.Fatalf("read exec reclaim result frame: %v", err)
	}
	if result.Type != proto.WSReclaimResult || result.LeaseID != "L_exec_fail" || result.ReclaimID != "rcl_exec_fail" || result.Status != proto.ReclaimQuarantine {
		t.Fatalf("exec cleaner failure frame=%+v, want quarantine for rcl_exec_fail/L_exec_fail", result)
	}
	// 证明隔离确实来自 cleaner 失败，而不是硬截止先到，两者都可能报 procs。
	if got := h.up.cleanupCalls(); len(got) != 1 || got[0] != "L_exec_fail/exec" {
		t.Fatalf("exec cleaner calls=%v, want [L_exec_fail/exec]", got)
	}
	if result.Error != cleanupFailure {
		t.Fatalf("exec cleaner failure error=%q, want %q", result.Error, cleanupFailure)
	}
	if len(result.ResourceVerdicts) != 2 {
		t.Fatalf("exec cleaner failure verdicts=%+v, want two resource verdicts", result.ResourceVerdicts)
	}
	for _, v := range result.ResourceVerdicts {
		if v.FailedStep != proto.ReclaimStepProcs || v.Ready {
			t.Fatalf("verdict for %s: step=%s ready=%t, want procs and not ready", v.Resource, v.FailedStep, v.Ready)
		}
	}
}

// #178 第一条：没有磁盘进程记录时（如 macOS / Windows），仍必须经
// exec 适配器终止真实子进程、释放资源。先等真实生产者发布记录，再删该记录。
func TestReclaimExecWithoutLeaseFileCompletes(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("drives a real sleep child and reads /proc to confirm termination")
	}
	dir := t.TempDir()
	n, err := New(Config{
		GatewayURL:   "http://127.0.0.1:1",
		Token:        "t",
		Device:       "mac1",
		DataDir:      dir,
		AllowExec:    true,
		Adapters:     map[string]Invoker{execResource: execadapter.New(dir), "desktop:agent-desktop": desktop.New(desktop.Config{})},
		Probe:        &Probe{DesktopHealth: func() error { return nil }},
		Decls:        []proto.AdapterDecl{execdecl.Declaration},
		DrainTimeout: 20 * time.Millisecond,
		AbortGrace:   2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	n.applyLease(proto.WSMessage{Type: proto.WSLeaseUpdate, Op: "grant", Lease: &proto.LeaseWire{
		ID: "L_exec_nofile", Device: "mac1", Resources: []string{"desktop:agent-desktop", execResource}, RemainingMillis: 60_000, Seq: 1,
	}})
	callDone := make(chan proto.WSMessage, 1)
	go func() {
		callDone <- n.handleCall(proto.WSMessage{
			Type: "call", CallID: "c_exec_nofile", DispatchID: "d_exec_nofile", LeaseID: "L_exec_nofile",
			Device: "mac1", Resource: execResource, Tool: "exec",
			Params: json.RawMessage(`{"argv":["sleep","60"],"timeout_seconds":120}`),
		})
	}()
	leasePath := filepath.Join(dir, "leases", "L_exec_nofile", "procs", "d_exec_nofile.json")
	var lp leaseProc
	deadline := time.Now().Add(10 * time.Second)
	for {
		b, err := os.ReadFile(leasePath)
		if err == nil && len(b) > 0 {
			if err := json.Unmarshal(b, &lp); err != nil {
				t.Fatal(err)
			}
			break
		}
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		if time.Now().After(deadline) {
			t.Fatal("real exec adapter did not publish process identity; cannot stage the no-file form")
		}
		time.Sleep(2 * time.Millisecond)
	}
	if lp.PID <= 0 {
		t.Fatalf("process record pid=%d, want the sleep child pid", lp.PID)
	}
	// macOS / Windows 上不写进程归属记录，删掉即得同一形态。
	if err := os.Remove(leasePath); err != nil {
		t.Fatal(err)
	}

	reclaimDone := make(chan proto.WSMessage, 1)
	go n.runReclaim(proto.WSMessage{
		Type: proto.WSReclaim, LeaseID: "L_exec_nofile", Device: "mac1",
		LeaseResources: []string{"desktop:agent-desktop", execResource}, Reason: proto.ReclaimRelease,
	}, func(msg proto.WSMessage) error {
		reclaimDone <- msg
		return nil
	})
	var result proto.WSMessage
	select {
	case result = <-reclaimDone:
	case <-time.After(10 * time.Second):
		t.Fatal("reclaim did not finish after adapter cleanup")
	}
	// 跨发布边界断言：节点发给网关的回收结果——非隔离、逐资源 verdict 全绿。
	if result.Status != proto.ReclaimOK {
		t.Fatalf("reclaim without a process record status=%s error=%s, want ok", result.Status, result.Error)
	}
	if len(result.FailedResources) != 0 {
		t.Fatalf("failed resources=%v, want none", result.FailedResources)
	}
	for _, v := range result.ResourceVerdicts {
		if v.Clean != proto.CleanProven || !v.Ready {
			t.Fatalf("verdict for %s=%+v, want clean proven and ready", v.Resource, v)
		}
	}
	select {
	case call := <-callDone:
		if call.Status != proto.CallSucceeded || call.DispatchID != "d_exec_nofile" {
			t.Fatalf("exec call result=%+v, want d_exec_nofile success", call)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("exec call did not return after adapter cleanup terminated the child")
	}
	if _, running, ok := procStartTime(lp.PID); !ok || running {
		t.Fatalf("sleep pid=%d still running after reclaim (probe ok=%t)", lp.PID, ok)
	}
}
