//go:build !windows

package exec

import (
	"context"
	"errors"
	"os/exec"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	execdecl "github.com/zlxlabs/agent-remote-use/adapter/exec/decl"
	"github.com/zlxlabs/agent-remote-use/internal/proctree"
	"github.com/zlxlabs/agent-remote-use/proto"
)

type fakeProcStarter struct {
	proctree.Starter
	killed, closed, cleaned int
	cleanupErr              error
	retained, termAttempted bool
}

func (s *fakeProcStarter) Terminate(ctx context.Context) error {
	if s.termAttempted {
		return nil
	}
	s.termAttempted = true
	s.killed++
	return s.Starter.Terminate(ctx)
}
func (s *fakeProcStarter) Release() {
	if !s.retained {
		s.Starter.Release()
		s.closed++
	}
}
func (s *fakeProcStarter) Cleanup(ctx context.Context) error {
	s.cleaned++
	_ = s.Terminate(ctx)
	s.Starter.Release()
	s.closed++
	return s.cleanupErr
}
func (s *fakeProcStarter) RetainForLease() bool { s.retained = true; return true }

type gateStarter struct {
	fakeProcStarter
	startedPID     atomic.Int64
	reached        chan struct{}
	startGate      chan struct{}
	cleanupGate    chan struct{}
	cleanupReached chan struct{}
}

func (s *gateStarter) AfterStart(cmd *exec.Cmd) error {
	if cmd.Process != nil {
		s.startedPID.Store(int64(cmd.Process.Pid))
	}
	if s.reached != nil {
		s.reached <- struct{}{}
	}
	if s.startGate != nil {
		<-s.startGate
	}
	return s.Starter.AfterStart(cmd)
}

func (s *gateStarter) Cleanup(ctx context.Context) error {
	if s.cleanupReached != nil {
		close(s.cleanupReached)
	}
	if s.cleanupGate != nil {
		<-s.cleanupGate
	}
	return s.fakeProcStarter.Cleanup(ctx)
}

func TestExecProcStarterLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(*testing.T)
	}{{"normal/multiple", normalAndMultipleJobs}, {"timeout", timeoutKillsNow}, {"cancel", cancelKillsNow}, {"cleanup failure retained until recleanup", cleanupFailureRetainedUntilRecleanup}, {"late registration taken over by cleanup", cleanupClaimsBeforeLateRegistration}, {"concurrent cleanup joins same result", concurrentCleanupJoinsSameResult}, {"late refusal failure surfaces", cleanupSurfacesLateRefusalFailure}} {
		t.Run(tc.name, tc.run)
	}
}
func normalAndMultipleJobs(t *testing.T) {
	one, two := &fakeProcStarter{}, &fakeProcStarter{}
	a := starterAdapter(t, one, two)
	runCall(a, []string{"true"}, time.Second)
	_, err := a.run(context.Background(), &execdecl.Internal{
		Params: execdecl.Params{Argv: []string{"true"}}, LeaseDir: a.DataDir, LeaseID: "L", DispatchID: "second",
	}, time.Second)
	must(t, err)
	counts(t, one, 0, 0, 0)
	counts(t, two, 0, 0, 0)
	must(t, a.CleanupSession("L", "exec"))
	counts(t, one, 1, 1, 1)
	counts(t, two, 1, 1, 1)
	must(t, a.CleanupSession("L", "exec")) // 再清是空成功，不得触发第二次 cleanup
	counts(t, one, 1, 1, 1)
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

func cleanupFailureRetainedUntilRecleanup(t *testing.T) {
	s := &fakeProcStarter{cleanupErr: errors.New("wait timeout")}
	a := starterAdapter(t, s)
	runCall(a, []string{"true"}, time.Second)
	mustIs(t, a.CleanupSession("L", "exec"), s.cleanupErr)
	mustIs(t, a.CleanupSession("L", "exec"), s.cleanupErr)
	counts(t, s, 1, 2, 2)
}

// 契约（#39 第一条）：清理认领先于启动登记时须等启动窗口内 run 落地：迟到 starter 被拒登记
// 并由本调用自行终止，清理确认其结束后才返回、调用 LEASE_EXPIRED 失败；改坏互斥交接会红。
func cleanupClaimsBeforeLateRegistration(t *testing.T) {
	s := &gateStarter{reached: make(chan struct{}), startGate: make(chan struct{})}
	a := New(t.TempDir())
	a.starterFactory = func() (procStarter, error) { return s, nil }
	invoke, cleanedUp, invokeDone := make(chan error, 1), make(chan error, 1), make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-invokeDone:
			return
		default:
		}
		if pid := int(s.startedPID.Load()); pid > 0 {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	go func() {
		defer close(invokeDone)
		invoke <- runCall(a, []string{"sleep", "424242"}, time.Minute)
	}()
	<-s.reached // afterStart 已入，认领计数必已递增
	go func() { cleanedUp <- a.CleanupSession("L", "exec") }()
	waitForCleanupClaimed(t, a, "L")
	select {
	case err := <-cleanedUp:
		t.Fatalf("cleanup returned before the late registration resolved: %v", err)
	default:
	}
	close(s.startGate)
	must(t, <-cleanedUp)
	if err := <-invoke; !proto.Is(err, proto.LEASE_EXPIRED) {
		t.Fatalf("late call err=%v want LEASE_EXPIRED", err)
	}
	counts(t, &s.fakeProcStarter, 1, 1, 1)
	if left := func() int { a.mu.Lock(); defer a.mu.Unlock(); return len(a.running) }(); left != 0 {
		t.Fatalf("leftover registrations after cleanup: %d", left)
	}
}

func concurrentCleanupJoinsSameResult(t *testing.T) {
	s := &gateStarter{fakeProcStarter: fakeProcStarter{cleanupErr: errors.New("job wait timeout")}}
	a := New(t.TempDir())
	a.starterFactory = func() (procStarter, error) { return s, nil }
	must(t, runCall(a, []string{"true"}, time.Second))
	synctest.Test(t, func(t *testing.T) {
		s.cleanupReached = make(chan struct{})
		s.cleanupGate = make(chan struct{})
		first, second := make(chan error, 1), make(chan error, 1)
		go func() { first <- a.CleanupSession("L", "exec") }()
		<-s.cleanupReached
		synctest.Wait()
		select {
		case err := <-first:
			t.Fatalf("first cleanup returned while still blocked: %v", err)
		default:
		}
		go func() { second <- a.CleanupSession("L", "exec") }()
		synctest.Wait()
		select {
		case err := <-second:
			t.Fatalf("second cleanup returned while still blocked: %v", err)
		default:
		}
		close(s.cleanupGate)
		mustIs(t, <-first, s.cleanupErr)
		mustIs(t, <-second, s.cleanupErr)
		counts(t, &s.fakeProcStarter, 1, 1, 1)
	})
}

func waitForCleanupClaimed(t *testing.T, a *Adapter, leaseID string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		a.mu.Lock()
		rec := a.leaseLifecycles[leaseID]
		claimed := rec != nil && rec.state == lifecycleCleaning
		a.mu.Unlock()
		if claimed {
			return
		}
		runtime.Gosched()
	}
	t.Fatalf("cleanup for lease %s did not enter cleaning state", leaseID)
}

// 契约：迟到 starter 终止失败浮出为清理失败，并发等待方拿同一错误，失败保留重执行；改坏收尾会红。
func cleanupSurfacesLateRefusalFailure(t *testing.T) {
	s := &gateStarter{reached: make(chan struct{}), startGate: make(chan struct{}), fakeProcStarter: fakeProcStarter{cleanupErr: errors.New("late kill failed")}}
	a := New(t.TempDir())
	a.starterFactory = func() (procStarter, error) { return s, nil }
	first, second, invokeDone := make(chan error, 1), make(chan error, 1), make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-invokeDone:
			return
		default:
		}
		if pid := int(s.startedPID.Load()); pid > 0 {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	go func() {
		defer close(invokeDone)
		_ = runCall(a, []string{"sleep", "424243"}, time.Minute)
	}()
	<-s.reached
	go func() { first <- a.CleanupSession("L", "exec") }()
	waitForCleanupClaimed(t, a, "L")
	go func() { second <- a.CleanupSession("L", "exec") }()
	notDone(t, first, "first cleanup") // 等两个认领/join 落地再关闸，保证迟到时序
	close(s.startGate)
	for _, ch := range []chan error{first, second} {
		mustIs(t, <-ch, s.cleanupErr)
	}
	<-invokeDone
	counts(t, &s.fakeProcStarter, 1, 2, 2)
	mustIs(t, a.CleanupSession("L", "exec"), s.cleanupErr)
	counts(t, &s.fakeProcStarter, 1, 3, 3)
}

func notDone(t *testing.T, errCh chan error, what string) {
	t.Helper()
	select {
	case err := <-errCh:
		t.Fatalf("%s returned while still blocked: %v", what, err)
	case <-time.After(200 * time.Millisecond):
	}
}

// 第一批 starter 清理成功，唯一失败来自迟到调用；覆盖 rec.err 会误报成功。
func TestCleanupReportsErrorFromLateRegistration(t *testing.T) {
	onTime := &gateStarter{cleanupReached: make(chan struct{}), cleanupGate: make(chan struct{})}
	lateErr := errors.New("late starter termination failed")
	late := &gateStarter{
		reached: make(chan struct{}), startGate: make(chan struct{}),
		fakeProcStarter: fakeProcStarter{cleanupErr: lateErr},
	}
	a := New(t.TempDir())
	starter := onTime
	a.starterFactory = func() (procStarter, error) { return starter, nil }
	must(t, runCall(a, []string{"true"}, time.Second))
	starter = late
	invoked, cleaned := make(chan error, 1), make(chan error, 1)
	go func() {
		_, err := a.run(context.Background(), &execdecl.Internal{
			Params: execdecl.Params{Argv: []string{"true"}}, LeaseDir: a.DataDir, LeaseID: "L", DispatchID: "late",
		}, time.Second)
		invoked <- err
	}()
	<-late.reached
	go func() { cleaned <- a.CleanupSession("L", "exec") }()
	<-onTime.cleanupReached
	close(late.startGate)
	if err := <-invoked; !proto.Is(err, proto.INTERNAL) || !strings.Contains(err.Error(), lateErr.Error()) {
		t.Errorf("late invoke error = %v, want INTERNAL with termination failure", err)
	}
	close(onTime.cleanupGate)
	mustIs(t, <-cleaned, lateErr)
}

// The child has started, but its registration has never returned. Cleanup must
// fail before the gate opens and continue to refuse the late registration.
func TestCleanupSessionDeadlineWhileRegistrationStalled(t *testing.T) {
	a := New(t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		s := &gateStarter{reached: make(chan struct{}), startGate: make(chan struct{})}
		a.starterFactory = func() (procStarter, error) { return s, nil }
		invoked := make(chan error, 1)
		go func() { invoked <- runCall(a, []string{"sleep", "60"}, time.Minute) }()
		<-s.reached
		cleaned := make(chan error, 1)
		go func() { cleaned <- a.CleanupSession("L", "exec") }()
		select {
		case err := <-cleaned:
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("cleanup returned %v, want deadline exceeded while registration is blocked", err)
			}
		case <-time.After(6 * time.Second):
			t.Error("cleanup did not return while registration was blocked")
		}
		close(s.startGate)
		if err := <-invoked; !proto.Is(err, proto.LEASE_EXPIRED) {
			t.Fatalf("late registration returned %v, want LEASE_EXPIRED", err)
		}
	})
}

type reclaimCauseFixture struct{ ctx context.Context }

func (c reclaimCauseFixture) Error() string                   { return "test reclaim" }
func (c reclaimCauseFixture) ReclaimContext() context.Context { return c.ctx }

type terminationDeadlineStarter struct {
	proctree.Starter
	started    chan struct{}
	terminates chan time.Time
}

func (s *terminationDeadlineStarter) AfterStart(cmd *exec.Cmd) error {
	if err := s.Starter.AfterStart(cmd); err != nil {
		return err
	}
	close(s.started)
	return nil
}

func (s *terminationDeadlineStarter) Terminate(ctx context.Context) error {
	deadline, _ := ctx.Deadline()
	s.terminates <- deadline
	return s.Starter.Terminate(ctx)
}

func TestExecUpstreamCancellationConsumesReclaimDeadline(t *testing.T) {
	a := New(t.TempDir())
	s := &terminationDeadlineStarter{started: make(chan struct{}), terminates: make(chan time.Time, 1)}
	a.starterFactory = func() (procStarter, error) { return s, nil }
	upstream, stopUpstream := context.WithCancelCause(context.Background())
	defer stopUpstream(nil)
	deadline := time.Now().Add(20 * time.Second)
	reclaim, stop := context.WithDeadline(context.Background(), deadline)
	defer stop()
	invoked := make(chan error, 1)
	go func() {
		_, err := a.InvokeContext(upstream, "exec", testParams(a.DataDir, "sleep", "60"))
		invoked <- err
	}()
	select {
	case <-s.started:
	case err := <-invoked:
		t.Fatalf("exec stopped before it started: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("exec did not start")
	}
	// Let cancellation reach the invocation without calling CancelCall. The
	// invocation now owns termination and must still honor the node's deadline.
	stopUpstream(reclaimCauseFixture{ctx: reclaim})
	select {
	case actual := <-s.terminates:
		if !actual.Equal(deadline) {
			t.Errorf("termination deadline = %s, want reclaim deadline %s", actual, deadline)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("termination was not requested")
	}
	select {
	case err := <-invoked:
		must(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("exec did not return after termination")
	}
}

func starterAdapter(t *testing.T, ss ...*fakeProcStarter) *Adapter {
	t.Helper()
	a := New(t.TempDir())
	i := 0
	a.starterFactory = func() (procStarter, error) { s := ss[i]; i++; return s, nil }
	return a
}
func runCall(a *Adapter, argv []string, timeout time.Duration) error {
	_, err := a.run(context.Background(), &execdecl.Internal{Params: execdecl.Params{Argv: argv}, LeaseDir: a.DataDir, LeaseID: "L", DispatchID: "call"}, timeout)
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
