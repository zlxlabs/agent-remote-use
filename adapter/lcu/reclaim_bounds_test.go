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
	listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	a, capture := newTestAdapter(t, "session", "LCU_JS_GATE", listener.Addr().String(), "GORACE", "atexit_sleep_ms=0")
	info := CallInfo{LeaseID: "lease-deadline", DispatchID: "dispatch", LeaseDir: t.TempDir()}
	const args = `{"code":"first","timeout_ms":1}`
	callDone := make(chan error, 1)
	go func() { _, err := a.InvokeCall(info, "js", []byte(args)); callDone <- err }()
	if err := listener.SetDeadline(time.Now().Add(15 * time.Second)); err != nil {
		t.Fatal(err)
	}
	gate, err := listener.AcceptTCP()
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Close()
	if err := awaitLCU(t, callDone); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("js: %v", err)
	}
	assertJSCapture(t, capture, args)
	a.mu.Lock()
	s := a.sessions[info.LeaseID]
	worker := s.worker
	a.mu.Unlock()
	defer worker.cmd.Process.Kill()
	if c, ok := any(a).(interface{ ClearSession(string, string) error }); ok {
		if err := c.ClearSession(info.LeaseID, resourceName); err == nil {
			t.Fatal("clear accepted live worker")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		if c, ok := any(a).(interface {
			CleanupSessionContext(context.Context, string, string) error
		}); ok {
			done <- c.CleanupSessionContext(ctx, info.LeaseID, resourceName)
		} else {
			done <- a.CleanupSession(info.LeaseID, resourceName)
		}
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "LCU-CLEANUP-FAILED") {
			t.Fatalf("cleanup=%v, want explicit cleanup failure", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cleanup remained blocked past deadline")
	}
	select {
	case <-worker.wait:
	default:
		if err := worker.cmd.Process.Kill(); err != nil {
			t.Fatal(err)
		}
	}
	awaitLCU(t, worker.wait)
	awaitLCU(t, s.idle)
	if err := a.CleanupSession(info.LeaseID, resourceName); err == nil {
		t.Fatal("automatic cleanup accepted missing evidence")
	}
	c, ok := any(a).(interface{ ClearSession(string, string) error })
	if !ok {
		t.Fatal("missing manual ClearSession")
	}
	if err := c.ClearSession(info.LeaseID, resourceName); err != nil {
		t.Fatalf("manual clear: %v", err)
	}
	assertJSCapture(t, capture, args)
}

func TestUnexpectedWorkerExitRequiresManualClear(t *testing.T) {
	a, capture := newTestAdapter(t, "session", "LCU_EXIT_AFTER_LIST", "1", "GORACE", "atexit_sleep_ms=0")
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
