package lcu

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"
)

func TestCleanupDeadlineAndManualClearAfterWorkerExit(t *testing.T) {
	const args = `{"code":"first","timeout_ms":1}`
	startBlocked := func(t *testing.T, leaseID string, useFastWait bool) (*Adapter, *leaseSession, string) {
		t.Helper()
		listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = listener.Close() })
		a, capture := newTestAdapter(t, "session", "LCU_JS_GATE", listener.Addr().String())
		if useFastWait {
			a.jsWaitContext = func(timeoutMS int) (context.Context, context.CancelFunc) {
				if timeoutMS != 1 {
					t.Errorf("jsWaitContext timeoutMS=%d want 1", timeoutMS)
				}
				if timeoutMS == 1 {
					return context.WithTimeout(context.Background(), 50*time.Millisecond)
				}
				return context.WithTimeout(context.Background(), time.Duration(timeoutMS+5000)*time.Millisecond)
			}
		}
		info := CallInfo{LeaseID: leaseID, DispatchID: "dispatch", LeaseDir: t.TempDir()}
		callDone := make(chan error, 1)
		go func() { _, err := a.InvokeCall(info, "js", []byte(args)); callDone <- err }()
		if err := listener.SetDeadline(time.Now().Add(15 * time.Second)); err != nil {
			t.Fatal(err)
		}
		gate, err := listener.AcceptTCP()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = gate.Close() })
		if err := awaitLCU(t, callDone); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("js: %v", err)
		}
		assertJSCapture(t, capture, args)
		a.mu.Lock()
		s := a.sessions[leaseID]
		a.mu.Unlock()
		t.Cleanup(func() { _ = s.worker.cmd.Process.Kill() })
		return a, s, capture
	}
	assertManualClearAfterExit := func(t *testing.T, a *Adapter, s *leaseSession, leaseID, capture string) {
		t.Helper()
		awaitLCU(t, s.worker.wait)
		awaitLCU(t, s.idle)
		if err := a.CleanupSession(leaseID, resourceName); err == nil {
			t.Fatal("automatic cleanup accepted missing evidence")
		}
		if err := a.ClearSession(leaseID, resourceName); err != nil {
			t.Fatalf("manual clear: %v", err)
		}
		assertJSCapture(t, capture, args)
	}

	t.Run("live ClearSession rejects active worker", func(t *testing.T) {
		const leaseID = "lease-clear-live"
		a, s, capture := startBlocked(t, leaseID, false)
		select {
		case <-s.worker.wait:
			t.Fatal("worker exited before ClearSession")
		default:
		}
		if err := a.ClearSession(leaseID, resourceName); err == nil {
			t.Fatal("clear accepted live worker")
		}
		assertManualClearAfterExit(t, a, s, leaseID, capture)
	})

	t.Run("cleanup deadline bounds live busy worker", func(t *testing.T) {
		const leaseID = "lease-deadline"
		a, s, capture := startBlocked(t, leaseID, true)
		select {
		case <-s.worker.wait:
			t.Fatal("worker exited before CleanupSessionContext")
		default:
		}
		select {
		case <-s.idle:
			t.Fatal("worker became idle before CleanupSessionContext")
		default:
		}
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- a.CleanupSessionContext(ctx, leaseID, resourceName) }()
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), "LCU-CLEANUP-FAILED") {
				t.Fatalf("cleanup=%v, want explicit cleanup failure", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("cleanup remained blocked past deadline")
		}
		select {
		case <-s.worker.wait:
		default:
			if err := s.worker.cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
		}
		assertManualClearAfterExit(t, a, s, leaseID, capture)
	})
}

func TestUnexpectedWorkerExitRequiresManualClear(t *testing.T) {
	a, capture := newTestAdapter(t, "session", "LCU_EXIT_AFTER_LIST", "1")
	lost := make(chan string, 1)
	a.opts.onLost = func(resource, lease string) { lost <- resource + ":" + lease }
	if _, err := a.InvokeCall(CallInfo{LeaseID: "lost"}, "instructions", nil); err != nil {
		t.Fatal(err)
	}
	if got := awaitLCU(t, lost); got != "desktop:lcu:lost" {
		t.Fatalf("lost=%q", got)
	}
	if err := a.CleanupSession("lost", resourceName); err == nil {
		t.Fatal("unexpected exit must remain quarantined without clean proof")
	}
	before := readCapturedFrames(t, capture)
	clearer, ok := any(a).(interface{ ClearSession(string, string) error })
	if !ok {
		t.Fatal("manual clear is unavailable after confirmed worker exit")
	}
	if err := clearer.ClearSession("lost", resourceName); err != nil {
		t.Fatalf("manual clear: %v", err)
	}
	after := readCapturedFrames(t, capture)
	if len(after) != len(before) {
		t.Fatalf("manual clear sent worker frames: before=%d after=%d", len(before), len(after))
	}
}
