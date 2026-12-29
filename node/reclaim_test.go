package node

import (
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
	"testing/synctest"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// fakeUpstream 是可阻塞、可计数的假上游，断言实际收到的 tool 与 params；
// 实现 SessionCleaner 模拟 WebBridge 的 close_session（回收中止分支用它）。
type fakeUpstream struct {
	mu               sync.Mutex
	tools            []string
	params           []string
	hold             chan struct{}
	holdOnce         sync.Once
	releaseOnCleanup bool     // CleanupSession 是否让挂起调用返回（模拟 close_session 生效）
	abortOnCleanup   bool     // close_session 放行时，挂起调用是否以中止错误结束
	cleanups         []string // "leaseID/resource"
	cleanupErrors    map[string]error
	// cleanupProbe 在每次 CleanupSession 时执行（如断言租约目录仍在），
	// 返回错误即视为该资源清理失败。
	cleanupProbe func(leaseID, resource string) error
	enter        chan struct{}
	healthErr    error
}

func (f *fakeUpstream) Invoke(tool string, params []byte) ([]byte, error) {
	f.mu.Lock()
	f.tools = append(f.tools, tool)
	f.params = append(f.params, string(params))
	hold := f.hold
	abort := f.abortOnCleanup
	f.mu.Unlock()
	if f.enter != nil {
		f.enter <- struct{}{}
	}
	if hold != nil {
		<-hold
	}
	if abort {
		return nil, errors.New("aborted by close_session")
	}
	return []byte(`{"tool":"` + tool + `"}`), nil
}

// releaseHold 放行挂起的调用；幂等。
func (f *fakeUpstream) releaseHold() {
	f.mu.Lock()
	hold := f.hold
	f.mu.Unlock()
	if hold != nil {
		f.holdOnce.Do(func() { close(hold) })
	}
}

// CleanupSession 模拟 close_session：记录会话引用（租约 ID 加资源）；
// releaseOnCleanup 为真时让挂起的调用返回（close_session 使 evaluate/wait 返回）。
func (f *fakeUpstream) CleanupSession(leaseID, resource string) error {
	f.mu.Lock()
	f.cleanups = append(f.cleanups, leaseID+"/"+resource)
	cleanupErr := f.cleanupErrors[resource]
	probe := f.cleanupProbe
	f.mu.Unlock()
	if probe != nil {
		if err := probe(leaseID, resource); err != nil {
			return err
		}
	}
	if f.releaseOnCleanup {
		f.releaseHold()
	}
	return cleanupErr
}

func (f *fakeUpstream) Health() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.healthErr
}

func (f *fakeUpstream) invokedTools() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.tools...)
}

func (f *fakeUpstream) cleanupCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.cleanups...)
}

func reclaimDecls() []proto.AdapterDecl {
	return []proto.AdapterDecl{{
		Name:     "fake",
		Resource: "echo",
		Actions: []proto.ActionDecl{
			{Name: "evaluate", Capability: "raw", Abortable: true},
			{Name: "wait", Capability: "ui", Abortable: true},
			{Name: "hold", Capability: "ui"},
		},
	}}
}

func TestAbortableMatchesBrowserResourceTemplate(t *testing.T) {
	decl := proto.AdapterDecl{Name: "webbridge", Resource: "browser:webbridge:*", Actions: []proto.ActionDecl{
		{Name: "evaluate", Abortable: true},
		{Name: "wait", Abortable: true},
	}}
	n := &Node{cfg: Config{Decls: []proto.AdapterDecl{decl}}}
	for _, tool := range []string{"evaluate", "wait"} {
		if !n.abortable("browser:webbridge:work", tool) {
			t.Errorf("abortable(browser:webbridge:work, %s)=false, want true from browser:webbridge:* declaration", tool)
		}
	}
	if n.abortable("browser:webbridge:work", "navigate") {
		t.Fatal("navigate must not be abortable")
	}
}

type nodeHarness struct {
	n       *Node
	up      *fakeUpstream
	now     time.Time
	nowMu   sync.Mutex
	replies chan proto.WSMessage
	dir     string
}

func newNodeHarness(t *testing.T, dir string) *nodeHarness {
	t.Helper()
	h := &nodeHarness{
		up:      &fakeUpstream{},
		now:     time.Now(),
		replies: make(chan proto.WSMessage, 8),
		dir:     dir,
	}
	n, err := New(Config{
		GatewayURL:   "http://127.0.0.1:1",
		Token:        "t",
		Device:       "mac1",
		DataDir:      dir,
		Adapters:     map[string]Invoker{"echo": h.up},
		Decls:        reclaimDecls(),
		DrainTimeout: 200 * time.Millisecond,
		AbortGrace:   100 * time.Millisecond,
		Connected:    make(chan struct{}, 1),
		StatusTicks:  make(chan struct{}),
	})
	if err != nil {
		t.Fatal(err)
	}
	n.cfg.Now = h.clockNow
	h.n = n
	return h
}

func (h *nodeHarness) advance(d time.Duration) {
	h.nowMu.Lock()
	h.now = h.now.Add(d)
	h.nowMu.Unlock()
}

func (h *nodeHarness) clockNow() time.Time {
	h.nowMu.Lock()
	defer h.nowMu.Unlock()
	return h.now
}

func (h *nodeHarness) grant(id, resource string, remaining int64, seq int64) {
	h.n.applyLease(proto.WSMessage{Type: proto.WSLeaseUpdate, Op: "grant", Lease: &proto.LeaseWire{
		ID: id, Device: "mac1", Resources: []string{resource}, RemainingMillis: remaining * 1000, Seq: seq,
	}})
}

func (h *nodeHarness) runReclaim(leaseID string, resources []string, reason string, override ...[]string) proto.WSMessage {
	var leaseResources []string
	if len(override) > 0 {
		leaseResources = override[0]
	} else if entry, ok := h.n.lookupLease(leaseID); ok {
		leaseResources = entry.wire.Resources
	}
	done := make(chan proto.WSMessage, 1)
	go h.n.runReclaim(proto.WSMessage{
		Type: proto.WSReclaim, LeaseID: leaseID, Device: "mac1",
		Resources: resources, LeaseResources: leaseResources, Reason: reason,
		ReclaimID: "rcl_" + leaseID,
	}, func(msg proto.WSMessage) error {
		done <- msg
		return nil
	})
	select {
	case msg := <-done:
		return msg
	case <-time.After(10 * time.Second):
		panic("reclaim did not finish")
	}
}

func (h *nodeHarness) call(callID, leaseID, tool string) proto.WSMessage {
	return h.n.handleCall(proto.WSMessage{
		Type: "call", CallID: callID, DispatchID: "d_" + callID,
		LeaseID: leaseID, Device: "mac1", Resource: "echo", Tool: tool,
		Params: json.RawMessage(`{"k":"v"}`),
	})
}

func TestReclaimContinuesAfterEachResourceCleanupFailure(t *testing.T) {
	for _, tc := range []struct {
		name           string
		failed         []string
		wantFailed     []string
		terminateFails bool
	}{
		{name: "all succeed"},
		{name: "one fails", failed: []string{"echo"}, wantFailed: []string{"echo"}},
		{name: "all fail", failed: []string{"echo", "echo2"}, wantFailed: []string{"echo", "echo2"}},
		{name: "process tree termination fails", terminateFails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			h := newNodeHarness(t, dir)
			h.n.inv["echo2"] = h.up
			h.up.mu.Lock()
			h.up.cleanupErrors = make(map[string]error)
			for _, resource := range tc.failed {
				h.up.cleanupErrors[resource] = errors.New("cleanup failed")
			}
			h.up.mu.Unlock()
			h.n.applyLease(proto.WSMessage{Type: proto.WSLeaseUpdate, Op: "grant", Lease: &proto.LeaseWire{
				ID: "L1", Device: "mac1", Resources: []string{"echo", "echo2"}, RemainingMillis: 60_000, Seq: 1,
			}})
			leaseDir := filepath.Join(dir, "leases", "L1")
			if err := os.MkdirAll(leaseDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(leaseDir, "private.txt"), []byte("private"), 0o600); err != nil {
				t.Fatal(err)
			}
			if tc.terminateFails {
				b, err := json.Marshal(leaseProc{PID: os.Getpid(), StartTime: "0"})
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(leaseDir, "lease.json"), b, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			wantStatus := proto.ReclaimOK
			wantCleanups := []string{"L1/echo", "L1/echo2"}
			wantFailed := tc.wantFailed
			if tc.terminateFails {
				wantStatus = proto.ReclaimQuarantine
				wantCleanups = nil
				wantFailed = []string{"echo", "echo2"}
			}
			res := h.runReclaim("L1", nil, proto.ReclaimRelease)
			if res.Status != wantStatus {
				t.Fatalf("reclaim status=%s want=%s error=%s", res.Status, wantStatus, res.Error)
			}
			if !slices.Equal(res.FailedResources, wantFailed) {
				t.Fatalf("failed_resources=%v want=%v", res.FailedResources, wantFailed)
			}
			if got := h.up.cleanupCalls(); !slices.Equal(got, wantCleanups) {
				t.Fatalf("cleanup calls=%v want=%v", got, wantCleanups)
			}
			_, statErr := os.Stat(leaseDir)
			if tc.terminateFails && statErr != nil || !tc.terminateFails && !os.IsNotExist(statErr) {
				t.Fatalf("lease dir stat err=%v terminate_failure=%t", statErr, tc.terminateFails)
			}
			if len(tc.wantFailed) > 0 {
				payload, err := json.Marshal(res)
				if err != nil {
					t.Fatal(err)
				}
				wantJSON := `"failed_resources":["` + strings.Join(tc.wantFailed, `","`) + `"]`
				if !strings.Contains(string(payload), wantJSON) {
					t.Fatalf("producer JSON lacks %s: %s", wantJSON, payload)
				}
			}
		})
	}
}

func TestReclaimAfterLeaseReleaseStillCleansResources(t *testing.T) {
	h := newNodeHarness(t, t.TempDir())
	h.grant("L1", "echo", 60, 1)
	h.n.applyLease(proto.WSMessage{Type: proto.WSLeaseUpdate, Op: "release", Lease: &proto.LeaseWire{
		ID: "L1", Device: "mac1", Seq: 2,
	}})

	res := h.runReclaim("L1", nil, proto.ReclaimRelease, []string{"echo"})
	if res.Status != proto.ReclaimOK {
		t.Fatalf("reclaim status=%s err=%s, want ok", res.Status, res.Error)
	}
	if got := h.up.cleanupCalls(); len(got) != 1 || got[0] != "L1/echo" {
		t.Fatalf("cleanup calls=%v, want [L1/echo] after lease release", got)
	}
}

func TestReclaimWithoutLeaseAndResourceListQuarantines(t *testing.T) {
	h := newNodeHarness(t, t.TempDir())
	res := h.runReclaim("missing", nil, proto.ReclaimExpired)
	if res.Status != proto.ReclaimQuarantine {
		t.Fatalf("reclaim status=%s err=%s, want quarantined without lease resources", res.Status, res.Error)
	}
	if res.Error == "" {
		t.Fatal("quarantined reclaim must explain missing lease resource list")
	}
}

func TestReclaimFailsClosedWithoutCleanupContract(t *testing.T) {
	for _, tc := range []struct {
		name   string
		remove bool
	}{
		{name: "missing invoker", remove: true},
		{name: "missing cleanup declaration"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newNodeHarness(t, t.TempDir())
			if tc.remove {
				delete(h.n.inv, "echo")
			} else {
				h.n.inv["echo"] = undeclaredCleanupTestInvoker{}
			}
			h.grant("lease-test", "echo", 60, 1)

			result := h.runReclaim("lease-test", nil, proto.ReclaimRelease)
			if len(result.ResourceVerdicts) != 1 {
				t.Fatalf("resource verdicts=%+v, want one failed verdict", result.ResourceVerdicts)
			}
			verdict := result.ResourceVerdicts[0]
			if verdict.Clean != proto.CleanUnknown || verdict.FailedStep != proto.ReclaimStepAdapterCleanup || verdict.Ready {
				t.Fatalf("verdict=%+v, want CleanUnknown adapter-cleanup failure and not ready", verdict)
			}
			if len(result.FailedResources) != 1 || result.FailedResources[0] != "echo" {
				t.Fatalf("failed resources=%v, want [echo] for quarantine", result.FailedResources)
			}
			if result.Error == "" {
				t.Fatal("fail-closed reclaim must report the cleanup error")
			}
			if tc.remove && !strings.Contains(result.Error, "no adapter registered for cleanup of echo") {
				t.Fatalf("error=%q, want missing-invoker reason", result.Error)
			}
			if !tc.remove && !strings.Contains(result.Error, "neither SessionCleaner nor NoSessionCleanup") {
				t.Fatalf("error=%q, want missing-contract reason", result.Error)
			}
		})
	}
}

func TestRunClearPreservesOperation(t *testing.T) {
	h := newNodeHarness(t, t.TempDir())
	var got proto.WSMessage
	h.n.runClear(proto.WSMessage{
		Type: proto.WSReclaimClear, Op: proto.ReclaimRevalidate, Device: "mac1",
		ReclaimID: "rcl_clear",
	}, func(msg proto.WSMessage) error {
		got = msg
		return nil
	})
	if got.Type != proto.WSReclaimResult || got.Op != proto.ReclaimRevalidate {
		t.Fatalf("reclaim clear result=%+v, want op=%q preserved", got, proto.ReclaimRevalidate)
	}
	if got.ReclaimID != "rcl_clear" {
		t.Fatalf("clear result reclaim_id=%q want rcl_clear", got.ReclaimID)
	}
}

func TestReclaimEchoesReclaimID(t *testing.T) {
	h := newNodeHarness(t, t.TempDir())
	h.grant("L1", "echo", 60, 1)
	res := h.runReclaim("L1", nil, proto.ReclaimRelease)
	if res.ReclaimID != "rcl_L1" {
		t.Fatalf("reclaim_result reclaim_id=%q want rcl_L1", res.ReclaimID)
	}
}

// 反例 2（节点部分）：旧租约倒计时到点后的调用被节点拒绝；
// 续期推送重新锚定倒计时。
func TestLeaseCountdownRejectsCalls(t *testing.T) {
	h := newNodeHarness(t, t.TempDir())
	h.grant("L1", "echo", 10, 1)

	res := h.call("c1", "L1", "echo")
	if res.Status != proto.CallSucceeded {
		t.Fatalf("call within countdown want SUCCEEDED got %s (%s)", res.Status, res.Error)
	}
	h.advance(11 * time.Second)
	res = h.call("c2", "L1", "echo")
	// callFailed 现在带结构化错误原文（CODE: message），断言代码前缀。
	if res.Status != proto.CallFailed || !strings.HasPrefix(res.Error, proto.LEASE_EXPIRED) {
		t.Fatalf("call after countdown want LEASE_EXPIRED got %s (%s)", res.Status, res.Error)
	}
	// testing.countdown-rejected-call-not-counted：被拒调用不进入执行
	// （上游次数不变）也不留在在途登记（去重/执行记录无残留），重试时
	// 不会因残留记录被误判。
	if got := h.up.invokedTools(); len(got) != 1 {
		t.Fatalf("rejected call must not reach upstream, invoked=%v", got)
	}
	h.n.opsMu.Lock()
	_, inFlight := h.n.inflight["d_c2"]
	h.n.opsMu.Unlock()
	if inFlight {
		t.Fatal("rejected call must not stay in the inflight registry")
	}
	// 续期推送重新锚定：调用恢复可用。
	h.grant("L1", "echo", 10, 2)
	res = h.call("c3", "L1", "echo")
	if res.Status != proto.CallSucceeded {
		t.Fatalf("call after renew want SUCCEEDED got %s (%s)", res.Status, res.Error)
	}
}

func TestInvalidLeaseCountdownRejectsCalls(t *testing.T) {
	for _, fields := range []string{``, `,"remaining_millis":0`, `,"remaining_millis":-1`, `,"remaining_seconds":60`} {
		t.Run(fields, func(t *testing.T) {
			h := newNodeHarness(t, t.TempDir())
			var msg proto.WSMessage
			if err := json.Unmarshal([]byte(`{"type":"lease_update","op":"grant","lease":{"id":"L1","seq":1,"resources":["echo"]`+fields+`}}`), &msg); err != nil {
				t.Fatal(err)
			}
			h.n.applyLease(msg)
			res := h.call("c1", "L1", "echo")
			if res.Status != proto.CallFailed || !strings.HasPrefix(res.Error, proto.LEASE_EXPIRED) || len(h.up.invokedTools()) != 0 {
				t.Fatalf("invalid countdown authorized a call: result=%+v invoked=%v", res, h.up.invokedTools())
			}
		})
	}
}

func TestLeaseCountdownUsesMillis(t *testing.T) {
	for _, tc := range []struct {
		name      string
		millis    int64
		wantAllow time.Duration
		wantExpAt time.Duration
	}{
		{name: "subsecond millis only", millis: 500, wantAllow: 499 * time.Millisecond, wantExpAt: 500 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newNodeHarness(t, t.TempDir())
			h.n.applyLease(proto.WSMessage{Type: proto.WSLeaseUpdate, Op: "grant", Lease: &proto.LeaseWire{
				ID: "L1", Device: "mac1", Resources: []string{"echo"},
				RemainingMillis: tc.millis, Seq: 1,
			}})
			h.advance(tc.wantAllow)
			if res := h.call("c_before", "L1", "echo"); res.Status != proto.CallSucceeded {
				t.Fatalf("call at +%s want SUCCEEDED got %s (%s)", tc.wantAllow, res.Status, res.Error)
			}
			h.advance(tc.wantExpAt - tc.wantAllow)
			before := len(h.up.invokedTools())
			if res := h.call("c_after", "L1", "echo"); res.Status != proto.CallFailed || !strings.HasPrefix(res.Error, proto.LEASE_EXPIRED) || len(h.up.invokedTools()) != before {
				t.Fatalf("call at +%s want LEASE_EXPIRED without invoke got %+v", tc.wantExpAt, res)
			}
		})
	}
}

// 网关锁外写可能乱序：节点丢弃不大于已见序号的租约更新。
func TestStaleLeaseUpdateDropped(t *testing.T) {
	h := newNodeHarness(t, t.TempDir())
	h.grant("L1", "echo2", 60, 2)
	h.grant("L1", "echo", 60, 1) // 旧序号的 grant 到达晚，必须被丢弃

	entry, ok := h.n.lookupLease("L1")
	if !ok {
		t.Fatal("lease L1 missing")
	}
	if len(entry.wire.Resources) != 1 || entry.wire.Resources[0] != "echo2" {
		t.Fatalf("stale grant applied: resources=%v want [echo2]", entry.wire.Resources)
	}

	// release 同一序号空间：seq=3 的 release 生效，旧 seq=2 不能复活租约。
	h.n.applyLease(proto.WSMessage{Type: proto.WSLeaseUpdate, Op: "release", Lease: &proto.LeaseWire{ID: "L1", Device: "mac1", Seq: 3}})
	if _, ok := h.n.lookupLease("L1"); ok {
		t.Fatal("release seq=3 should delete lease")
	}
	h.n.applyLease(proto.WSMessage{Type: proto.WSLeaseUpdate, Op: "grant", Lease: &proto.LeaseWire{ID: "L1", Device: "mac1", Resources: []string{"echo"}, Seq: 2, RemainingMillis: 60_000}})
	if _, ok := h.n.lookupLease("L1"); ok {
		t.Fatal("stale grant must not resurrect lease")
	}
}

// 回收开始后未启动上游的调用不再启动，返回 LEASE_EXPIRED（至多一次）。
func TestReclaimCancelsUnstartedCalls(t *testing.T) {
	h := newNodeHarness(t, t.TempDir())
	h.grant("L1", "echo", 60, 1)

	env := &callEnv{CallID: "c1", DispatchID: "d1", LeaseID: "L1", Device: "mac1", Resource: "echo", Tool: "echo", n: h.n}
	if err := h.n.beginInflight(env); err != nil {
		t.Fatal(err)
	}
	go h.n.runReclaim(proto.WSMessage{LeaseID: "L1", LeaseResources: []string{"echo"}}, func(msg proto.WSMessage) error {
		h.replies <- msg
		return nil
	})
	select {
	case <-env.ctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("reclaim did not cancel the prepare context")
	}
	_, err := h.n.markStarted(env)
	h.n.finishInflight("d1")
	select {
	case res := <-h.replies:
		if res.Status != proto.ReclaimOK {
			t.Fatalf("reclaim status=%s err=%s", res.Status, res.Error)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reclaim did not finish")
	}
	if !proto.Is(err, proto.LEASE_EXPIRED) {
		t.Fatalf("unstarted call after reclaim want LEASE_EXPIRED got %v", err)
	}
	if got := h.up.invokedTools(); len(got) != 0 {
		t.Fatalf("upstream must not be invoked after reclaim, got %v", got)
	}
}

// 回收等待在途调用返回后继续（不超时不中止），完成后删租约目录。
func TestReclaimWaitsInflightThenCompletes(t *testing.T) {
	dir := t.TempDir()
	h := newNodeHarness(t, dir)
	h.grant("L1", "echo", 60, 1)

	leaseDir := filepath.Join(dir, "leases", "L1")
	if err := os.MkdirAll(leaseDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(leaseDir, "f.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	h.up.mu.Lock()
	h.up.hold = make(chan struct{})
	h.up.enter = make(chan struct{}, 1)
	h.up.mu.Unlock()
	done := make(chan proto.WSMessage, 1)
	go func() { done <- h.call("c1", "L1", "echo") }()
	select {
	case <-h.up.enter:
	case <-time.After(10 * time.Second):
		t.Fatal("upstream not entered")
	}

	rec := make(chan proto.WSMessage, 1)
	go h.n.runReclaim(proto.WSMessage{Type: proto.WSReclaim, LeaseID: "L1", Device: "mac1", LeaseResources: []string{"echo"}, Reason: proto.ReclaimExpired},
		func(msg proto.WSMessage) error { rec <- msg; return nil })

	h.up.releaseHold()
	select {
	case res := <-rec:
		if res.Status != proto.ReclaimOK {
			t.Fatalf("reclaim status=%s err=%s", res.Status, res.Error)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("reclaim did not finish after inflight returned")
	}
	if _, err := os.Stat(leaseDir); !os.IsNotExist(err) {
		t.Fatalf("lease dir must be removed, err=%v", err)
	}
	res := <-done
	if res.Status != proto.CallSucceeded {
		t.Fatalf("inflight call should complete normally, got %s", res.Status)
	}
}

// 反例 22 第一支：等待超时后仍有可中止调用，close_session 后全部返回，
// 回收继续完成；会话引用是租约 ID 加资源。
func TestReclaimAbortBranchClosesSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newNodeHarness(t, t.TempDir())
		h.grant("L1", "echo", 60, 1)

		h.up.mu.Lock()
		h.up.hold = make(chan struct{})
		h.up.enter = make(chan struct{}, 1)
		h.up.releaseOnCleanup = true // close_session 使 evaluate 返回
		h.up.abortOnCleanup = true   // evaluate 返回中止错误而非假装正常完成
		h.up.mu.Unlock()
		done := make(chan proto.WSMessage, 1)
		go func() { done <- h.call("c1", "L1", "evaluate") }()
		select {
		case <-h.up.enter:
		case <-time.After(10 * time.Second):
			t.Fatal("upstream not entered")
		}

		res := h.runReclaim("L1", nil, proto.ReclaimExpired)
		if res.Status != proto.ReclaimOK {
			t.Fatalf("reclaim after close_session want ok got %s (%s)", res.Status, res.Error)
		}
		cleanups := h.up.cleanupCalls()
		if len(cleanups) != 1 || cleanups[0] != "L1/echo" {
			t.Fatalf("close_session calls=%v want [L1/echo]", cleanups)
		}
		callResult := <-done
		// callFailed 对非结构化错误保留原因（PR #9 收口）：INTERNAL 前缀 + 原文。
		if callResult.Status != proto.CallFailed || !strings.HasPrefix(callResult.Error, proto.INTERNAL) || !strings.Contains(callResult.Error, "aborted by close_session") {
			t.Fatalf("aborted call terminal result=%s error=%q, want FAILED / INTERNAL: <reason>", callResult.Status, callResult.Error)
		}
		if res.DispatchID != "d_c1" {
			t.Fatalf("reclaim evidence dispatch_id=%q, want d_c1", res.DispatchID)
		}
		payload, err := json.Marshal(res)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(payload), `"dispatch_id":"d_c1"`) {
			t.Fatalf("serialized reclaim evidence lacks aborted dispatch_id: %s", payload)
		}
		// reclaim-result-fake-status-lost：中止调用的真实终态 FAILED 随专用
		// 字段上报，aru call result 与回收证据都看到 FAILED。
		if !strings.Contains(string(payload), `"aborted_result":{"dispatch_ids":["d_c1"],"status":"FAILED"}`) {
			t.Fatalf("serialized reclaim evidence lacks aborted call status: %s", payload)
		}
	})
}

// 反例 22 第二支：close_session 后 5 秒仍不返回 → quarantined。
func TestReclaimAbortBranchNotReturnedQuarantines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newNodeHarness(t, t.TempDir())
		h.grant("L1", "echo", 60, 1)

		h.up.mu.Lock()
		h.up.hold = make(chan struct{})
		h.up.enter = make(chan struct{}, 1)
		h.up.mu.Unlock()
		done := make(chan proto.WSMessage, 1)
		go func() { done <- h.call("c1", "L1", "wait") }()
		select {
		case <-h.up.enter:
		case <-time.After(10 * time.Second):
			t.Fatal("upstream not entered")
		}

		res := h.runReclaim("L1", nil, proto.ReclaimExpired)
		if res.Status != proto.ReclaimQuarantine {
			t.Fatalf("unreturned abortable call want quarantined got %s", res.Status)
		}
		// 调用仍挂起：释放后确认调用方收到结果（现场不受回收影响）。
		h.up.releaseHold()
		if r := <-done; r.Status != proto.CallSucceeded {
			t.Fatalf("call result lost: %s", r.Status)
		}
	})
}

// 反例 22 第二支：不可中止动作不执行 close_session，直接 quarantined。
func TestReclaimNonAbortableQuarantines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newNodeHarness(t, t.TempDir())
		h.grant("L1", "echo", 60, 1)

		h.up.mu.Lock()
		h.up.hold = make(chan struct{})
		h.up.enter = make(chan struct{}, 1)
		h.up.mu.Unlock()
		done := make(chan struct{})
		go func() { defer close(done); h.call("c1", "L1", "hold") }()
		select {
		case <-h.up.enter:
		case <-time.After(10 * time.Second):
			t.Fatal("upstream not entered")
		}

		res := h.runReclaim("L1", nil, proto.ReclaimExpired)
		if res.Status != proto.ReclaimQuarantine {
			t.Fatalf("non-abortable action want quarantined got %s", res.Status)
		}
		if got := h.up.cleanupCalls(); len(got) != 0 {
			t.Fatalf("close_session must not run for non-abortable actions, got %v", got)
		}
		h.up.releaseHold()
		<-done
	})
}

// 反例 18：PID 被无关进程复用（启动时间不匹配）时不误杀，进隔离。
func TestReclaimPIDReuseQuarantines(t *testing.T) {
	dir := t.TempDir()
	h := newNodeHarness(t, dir)
	h.grant("L1", "echo", 60, 1)

	leaseDir := filepath.Join(dir, "leases", "L1")
	if err := os.MkdirAll(leaseDir, 0o700); err != nil {
		t.Fatal(err)
	}
	self := os.Getpid()
	b, _ := json.Marshal(leaseProc{PID: self, StartTime: "0"})
	if err := os.WriteFile(filepath.Join(leaseDir, "lease.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}

	res := h.runReclaim("L1", nil, proto.ReclaimExpired)
	if res.Status != proto.ReclaimQuarantine {
		t.Fatalf("pid reuse want quarantined got %s (%s)", res.Status, res.Error)
	}
	// 测试进程自身未被误杀（能继续执行到这里即证明）。
	if runtime.GOOS == "linux" {
		if _, err := os.Stat(fmt.Sprintf("/proc/%d", self)); err != nil {
			t.Fatalf("own process must survive: %v", err)
		}
	}
}

// lease.json 声明的进程归属可确认时，回收终止进程组并成功完成。
func TestReclaimKillsLeasedProcessGroup(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("process start time probing is linux-only")
	}
	dir := t.TempDir()
	h := newNodeHarness(t, dir)
	h.grant("L1", "echo", 60, 1)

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
	b, _ := json.Marshal(leaseProc{PID: cmd.Process.Pid, StartTime: start})
	if err := os.WriteFile(filepath.Join(leaseDir, "lease.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}

	res := h.runReclaim("L1", nil, proto.ReclaimExpired)
	if res.Status != proto.ReclaimOK {
		t.Fatalf("reclaim with killable process want ok got %s (%s)", res.Status, res.Error)
	}
	// 子进程已被终止：Wait 返回而非挂起。
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("child exited cleanly, want killed by signal")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("child process survived reclaim")
	}
}

// 反例 6（节点部分）：断连只是没有新调用，节点不自行杀进程、不删目录，
// 现场原样保留到网关下令回收。
func TestDisconnectKeepsScene(t *testing.T) {
	dir := t.TempDir()
	h := newNodeHarness(t, dir)
	h.grant("L1", "echo", 60, 1)

	h.up.mu.Lock()
	h.up.hold = make(chan struct{})
	h.up.enter = make(chan struct{}, 1)
	h.up.mu.Unlock()
	done := make(chan proto.WSMessage, 1)
	go func() { done <- h.call("c1", "L1", "echo") }()
	select {
	case <-h.up.enter:
	case <-time.After(10 * time.Second):
		t.Fatal("upstream not entered")
	}

	// 模拟断连：serve 读循环退出，节点不做任何回收动作。
	// 这里直接检查状态不变：租约仍在表中、进程未被终止。
	if _, ok := h.n.lookupLease("L1"); !ok {
		t.Fatal("lease must stay after disconnect")
	}
	h.up.releaseHold()
	if r := <-done; r.Status != proto.CallSucceeded {
		t.Fatalf("call should finish normally: %s", r.Status)
	}
	// 断连后倒计时到点也只拒绝新调用，不触发清理。
	h.advance(time.Hour)
	if _, ok := h.n.lookupLease("L1"); !ok {
		t.Fatal("expired countdown must not delete lease entry without gateway order")
	}
}

// 对照 #449 C1：全量回收封锁整份租约——窗口内该租约下的每个资源都拒绝启动，
// 且封锁不依赖本次信封里点名的资源列表。
func TestFullReclaimBlocksEveryResourceOfLease(t *testing.T) {
	h := newNodeHarness(t, t.TempDir())
	h.n.inv["echo2"] = h.up
	h.n.applyLease(proto.WSMessage{Type: proto.WSLeaseUpdate, Op: "grant", Lease: &proto.LeaseWire{
		ID: "L1", Device: "mac1", Resources: []string{"echo", "echo2"}, RemainingMillis: 60_000, Seq: 1,
	}})
	entered, release := make(chan struct{}), make(chan struct{})
	h.n.reclaimPause = func(leaseID string) {
		if leaseID != "L1" {
			return
		}
		close(entered)
		<-release
	}
	done := make(chan proto.WSMessage, 1)
	go func() { done <- h.runReclaim("L1", nil, proto.ReclaimRelease) }()
	awaitGate(t, entered, "full reclaim pause after registering the scope")
	if scope := h.n.reclaiming["L1"]; scope == nil || !scope.blocks("desktop:agent-desktop") {
		t.Fatalf("full reclaim must block the whole lease, scope = %+v", scope)
	}
	for _, resource := range []string{"echo", "echo2"} {
		got := h.n.handleCall(proto.WSMessage{Type: "call", CallID: "c_" + resource, DispatchID: "d_" + resource,
			LeaseID: "L1", Device: "mac1", Resource: resource, Tool: "evaluate", Params: json.RawMessage(`{"k":"v"}`)})
		if got.Status != proto.CallFailed || !errorCodeMatches(got.Error, proto.LEASE_EXPIRED) {
			t.Fatalf("%s call during full reclaim = %s %s, want LEASE_EXPIRED", resource, got.Status, got.Error)
		}
	}
	if got := h.up.invokedTools(); len(got) != 0 {
		t.Fatalf("full reclaim let calls reach upstream: %v", got)
	}
	close(release)
	if got := awaitGate(t, done, "full reclaim result"); got.Status != proto.ReclaimOK {
		t.Fatalf("full reclaim = %s %s", got.Status, got.Error)
	}
}

// 封锁按登记解除：同一租约上两路部分回收并发时，先结束的一路只撤自己的资源，
// 另一路的封锁保留到它自己结束。
func TestReclaimScopeReleasedPerRegistration(t *testing.T) {
	n := &Node{reclaiming: make(map[string]*reclaimScope)}
	n.registerReclaimLocked("L1", []string{"echo"}, false)
	n.registerReclaimLocked("L1", []string{"echo2"}, false)
	n.registerReclaimLocked("L2", nil, true)
	n.releaseReclaimLocked("L1", []string{"echo"}, false)
	if n.reclaiming["L1"].blocks("echo") {
		t.Fatal("finished partial reclaim still blocks its own resource")
	}
	if !n.reclaiming["L1"].blocks("echo2") {
		t.Fatal("concurrent partial reclaim on the same lease lost its block")
	}
	if !n.reclaiming["L2"].blocks("echo") || !n.reclaiming["L2"].blocks("desktop:agent-desktop") {
		t.Fatalf("full reclaim must block every resource of its lease, scope = %+v", n.reclaiming["L2"])
	}
	n.releaseReclaimLocked("L1", []string{"echo2"}, false)
	if scope := n.reclaiming["L1"]; scope != nil {
		t.Fatalf("scope must disappear with its last registration, got %+v", scope)
	}
	if !n.reclaiming["L2"].blocks("echo2") {
		t.Fatal("releasing L1 must not clear L2's full reclaim block")
	}
}
