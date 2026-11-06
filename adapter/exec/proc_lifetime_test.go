//go:build !windows

package exec

import (
	"errors"
	"runtime"
	"testing"
	"time"

	execdecl "github.com/zlxlabs/agent-remote-use/adapter/exec/decl"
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

func TestExecProcStarterLifecycle(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(*testing.T)
	}{{"normal/multiple", normalAndMultipleJobs}, {"timeout", timeoutKillsNow}, {"cancel", cancelKillsNow}, {"wait timeout/close once", waitTimeoutClosesOnce}} {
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
func waitTimeoutClosesOnce(t *testing.T) {
	s := &fakeProcStarter{cleanupErr: errors.New("wait timeout")}
	a := starterAdapter(t, s)
	runCall(a, []string{"true"}, time.Second)
	mustIs(t, a.CleanupSession("L", "exec"), s.cleanupErr)
	must(t, a.CleanupSession("L", "exec"))
	counts(t, s, 1, 1, 1)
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
