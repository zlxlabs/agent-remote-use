//go:build !windows

package exec

import (
	"errors"
	"os/exec"
	"runtime"
	"testing"
	"time"

	execdecl "github.com/zlxlabs/agent-remote-use/adapter/exec/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

type fakeProcStarter struct {
	posixProcStarter
	killed, closed, cleaned int
	cleanupErr              error
	retained, termAttempted bool
}

func (s *fakeProcStarter) terminate() error {
	if s.termAttempted {
		return nil
	}
	s.termAttempted = true
	s.killed++
	return s.posixProcStarter.terminate()
}
func (s *fakeProcStarter) release() {
	if !s.retained {
		s.closed++
	}
}
func (s *fakeProcStarter) cleanup() error {
	s.cleaned++
	_ = s.terminate()
	s.closed++
	return s.cleanupErr
}
func (s *fakeProcStarter) retainForLease() bool { s.retained = true; return true }

// gateStarter 在 afterStart→登记交接处和 cleanup 内部插可控暂停点，
// 用于测清理认领接管迟到登记、并发清理等同信号同结果。reached 在 afterStart
// 入口（必已过 beginLeaseRun、未到登记）发信号，供测试确定性对齐时序。
type gateStarter struct {
	fakeProcStarter
	reached     chan struct{}
	startGate   chan struct{}
	cleanupGate chan struct{}
}

func (s *gateStarter) afterStart(cmd *exec.Cmd) error {
	if s.reached != nil {
		s.reached <- struct{}{}
	}
	if s.startGate != nil {
		<-s.startGate
	}
	return s.posixProcStarter.afterStart(cmd)
}

func (s *gateStarter) cleanup() error {
	if s.cleanupGate != nil {
		<-s.cleanupGate
	}
	return s.fakeProcStarter.cleanup()
}

func TestExecProcStarterLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(*testing.T)
	}{{"normal/multiple", normalAndMultipleJobs}, {"timeout", timeoutKillsNow}, {"cancel", cancelKillsNow}, {"cleanup failure retained until recleanup", cleanupFailureRetainedUntilRecleanup}, {"late registration taken over by cleanup", cleanupClaimsBeforeLateRegistration}, {"concurrent cleanup joins same result", concurrentCleanupJoinsSameResult}} {
		t.Run(tc.name, tc.run)
	}
}
func normalAndMultipleJobs(t *testing.T) {
	one, two := &fakeProcStarter{}, &fakeProcStarter{}
	a := starterAdapter(t, one, two)
	runCall(a, []string{"true"}, time.Second)
	runCall(a, []string{"true"}, time.Second)
	counts(t, one, 0, 0, 0)
	counts(t, two, 0, 0, 0)
	must(t, a.CleanupSession("L", "exec"))
	counts(t, one, 1, 1, 1)
	counts(t, two, 1, 1, 1)
	// 清理成功即所有权移交完成：再清是空成功，不得触发第二次 cleanup。
	must(t, a.CleanupSession("L", "exec"))
	counts(t, one, 1, 1, 1)
	counts(t, two, 1, 1, 1)
}
func timeoutKillsNow(t *testing.T) {
	s := &fakeProcStarter{}
	a := starterAdapter(t, s)
	runCall(a, []string{"sleep", "30"}, 50*time.Millisecond)
	counts(t, s, 1, 0, 0)
	must(t, a.CleanupSession("L", "exec"))
}
func cancelKillsNow(t *testing.T) {
	s := &fakeProcStarter{}
	a := starterAdapter(t, s)
	done := make(chan error, 1)
	go func() { done <- runCall(a, []string{"sleep", "30"}, time.Minute) }()
	cancelWhenRegistered(t, a)
	must(t, <-done)
	counts(t, s, 1, 0, 0)
	must(t, a.CleanupSession("L", "exec"))
}

// 契约（#39 第二条）：清理失败不是「列表取走即完成」——失败结果保留，
// 下一次显式清理重新执行 cleanup 而不是空成功。
// 改坏 exec.go（提前发完成信号或丢弃失败 starter）会红。
func cleanupFailureRetainedUntilRecleanup(t *testing.T) {
	s := &fakeProcStarter{cleanupErr: errors.New("wait timeout")}
	a := starterAdapter(t, s)
	runCall(a, []string{"true"}, time.Second)
	mustIs(t, a.CleanupSession("L", "exec"), s.cleanupErr)
	mustIs(t, a.CleanupSession("L", "exec"), s.cleanupErr)
	counts(t, s, 1, 2, 2)
}

// 契约（#39 第一条）：清理认领抢在启动登记之前时，必须等待启动窗口内
// 在途的 run 落地；迟到的 starter 被拒绝登记、由本调用自行终止，本轮清理
// 确认其结束后才返回；无遗留登记，调用以 LEASE_EXPIRED 失败。
// 改坏 exec.go 的互斥交接（空表直接返回、或不等 inflight）会红。
func cleanupClaimsBeforeLateRegistration(t *testing.T) {
	s := &gateStarter{reached: make(chan struct{}), startGate: make(chan struct{})}
	a := New(t.TempDir())
	a.starterFactory = func() (procStarter, error) { return s, nil }
	t.Cleanup(func() { _ = exec.Command("pkill", "-f", "sleep 424242").Run() })
	invoke := make(chan error, 1)
	go func() { invoke <- runCall(a, []string{"sleep", "424242"}, time.Minute) }()
	// afterStart 已入（必已过启动登记前的认领计数）才启动清理，对齐时序。
	<-s.reached
	cleanedUp := make(chan error, 1)
	go func() { cleanedUp <- a.CleanupSession("L", "exec") }()
	select {
	case err := <-cleanedUp:
		t.Fatalf("cleanup returned before the late registration resolved: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	close(s.startGate)
	must(t, <-cleanedUp)
	if err := <-invoke; !proto.Is(err, proto.LEASE_EXPIRED) {
		t.Fatalf("late call err=%v want LEASE_EXPIRED", err)
	}
	counts(t, &s.fakeProcStarter, 1, 1, 1) // 由本调用自行终止并关闭，无第二次清理
	a.mu.Lock()
	left := len(a.running)
	a.mu.Unlock()
	if left != 0 {
		t.Fatalf("leftover registrations after cleanup: %d", left)
	}
}

// 契约（#39 第二条）：并发 CleanupSession 等同一个完成信号、拿同一个结果，
// cleanup 只执行一次；第二个调用不得在首个清理仍在进行时以空表返回 nil。
// 改坏 exec.go（先 delete 后清理）会红。
func concurrentCleanupJoinsSameResult(t *testing.T) {
	s := &gateStarter{cleanupGate: make(chan struct{}), fakeProcStarter: fakeProcStarter{cleanupErr: errors.New("job wait timeout")}}
	a := New(t.TempDir())
	a.starterFactory = func() (procStarter, error) { return s, nil }
	must(t, runCall(a, []string{"true"}, time.Second))
	first := make(chan error, 1)
	go func() { first <- a.CleanupSession("L", "exec") }()
	select {
	case err := <-first:
		t.Fatalf("first cleanup returned while starter cleanup still blocked: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	second := make(chan error, 1)
	go func() { second <- a.CleanupSession("L", "exec") }()
	select {
	case err := <-second:
		t.Fatalf("second cleanup returned empty success while first still cleaning: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	close(s.cleanupGate)
	mustIs(t, <-first, s.cleanupErr)
	mustIs(t, <-second, s.cleanupErr)
	counts(t, &s.fakeProcStarter, 1, 1, 1) // cleanup 只执行一次，等待方拿到同一失败结果
}
func starterAdapter(t *testing.T, ss ...*fakeProcStarter) *Adapter {
	t.Helper()
	a := New(t.TempDir())
	i := 0
	a.starterFactory = func() (procStarter, error) { s := ss[i]; i++; return s, nil }
	return a
}
func runCall(a *Adapter, argv []string, timeout time.Duration) error {
	_, err := a.run(&execdecl.Internal{Params: execdecl.Params{Argv: argv}, LeaseDir: a.DataDir, LeaseID: "L", DispatchID: "call"}, timeout)
	return err
}
func cancelWhenRegistered(t *testing.T, a *Adapter) {
	t.Helper()
	d := time.NewTimer(2 * time.Second)
	defer d.Stop()
	for !a.CancelCall("call") {
		select {
		case <-d.C:
			t.Fatal("call not registered")
		default:
			runtime.Gosched()
		}
	}
}
func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func mustIs(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("error=%v want %v", err, want)
	}
}
func counts(t *testing.T, s *fakeProcStarter, killed, closed, cleaned int) {
	t.Helper()
	if s.killed != killed || s.closed != closed || s.cleaned != cleaned {
		t.Fatalf("counts=%d/%d/%d want %d/%d/%d", s.killed, s.closed, s.cleaned, killed, closed, cleaned)
	}
}
