package lcu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// The TCP gate is test control only. All MCP frames still use stdin/stdout.
func helperJSGate(addr string) bool {
	conn, err := net.DialTimeout("tcp", addr, 10*time.Second)
	if err != nil {
		os.Exit(108)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	var action [1]byte
	if _, err := io.ReadFull(conn, action[:]); err != nil {
		return false
	}
	if action[0] == 'r' {
		return true
	}
	if action[0] != 'c' || os.Stdout.Close() != nil {
		os.Exit(109)
	}
	// Tell the test that stdout is gone, but stay alive until the gate closes.
	if _, err := conn.Write([]byte{'c'}); err != nil {
		os.Exit(110)
	}
	_, _ = io.ReadFull(conn, action[:])
	return false
}

func TestJSTimeoutKeepsLeaseBusyUntilReplyOrExit(t *testing.T) {
	for _, exit := range []bool{false, true} {
		name := "late reply"
		if exit {
			name = "worker death"
		}
		t.Run(name, func(t *testing.T) {
			listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			lost := make(chan string, 2)
			a, capture := newTestAdapter(t, "session", "LCU_JS_GATE", listener.Addr().String(), "GORACE", "atexit_sleep_ms=0")
			a.opts.onLost = func(resource, lease string) { lost <- resource + ":" + lease }
			info := CallInfo{LeaseID: "lease-timeout", DispatchID: "timed-out", LeaseDir: t.TempDir()}
			const first = `{"code":"first","timeout_ms":1}`
			const second = `{"code":"second","timeout_ms":1}`
			done := make(chan error, 1)
			go func() {
				_, err := a.InvokeCall(info, "js", []byte(first))
				done <- err
			}()
			if err := listener.SetDeadline(time.Now().Add(15 * time.Second)); err != nil {
				t.Fatal(err)
			}
			gate, err := listener.AcceptTCP() // Worker already captured the first request.
			if err != nil {
				t.Fatal(err)
			}
			defer gate.Close()
			if err := gate.SetDeadline(time.Now().Add(15 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if err := awaitLCU(t, done); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("first js error=%v want deadline exceeded", err)
			}
			a.mu.Lock()
			s := a.sessions[info.LeaseID]
			idle, worker := s.idle, s.worker
			a.mu.Unlock()
			if _, err := a.InvokeCall(info, "js", []byte(second)); !proto.Is(err, proto.BUSY) {
				t.Fatalf("js after timeout error=%v want BUSY", err)
			}
			assertJSCapture(t, capture, first)

			if exit {
				if _, err := gate.Write([]byte{'c'}); err != nil {
					t.Fatal(err)
				}
				var ack [1]byte
				if _, err := io.ReadFull(gate, ack[:]); err != nil || ack[0] != 'c' {
					t.Fatalf("worker stdout-close ack=%q err=%v", ack, err)
				}
				awaitLCU(t, worker.client.closed)
				if _, err := a.InvokeCall(info, "js", []byte(second)); !proto.Is(err, proto.BUSY) {
					t.Fatalf("js with live worker and closed stdout error=%v want BUSY", err)
				}
				if err := gate.Close(); err != nil {
					t.Fatal(err)
				}
				awaitLCU(t, idle)
				if got := awaitLCU(t, lost); got != "desktop:lcu:lease-timeout" {
					t.Fatalf("onLost=%q", got)
				}
				if _, err := a.InvokeCall(info, "js", []byte(second)); !errors.Is(err, io.EOF) {
					t.Fatalf("js after worker exit error=%v want EOF, not BUSY", err)
				}
				assertJSCapture(t, capture, first)
				return
			}

			if _, err := gate.Write([]byte{'r'}); err != nil {
				t.Fatal(err)
			}
			awaitLCU(t, idle)
			// The late reply contains an image. It must not be processed or published.
			if files, err := os.ReadDir(info.LeaseDir); err != nil || len(files) != 0 {
				t.Fatalf("files after discarding late reply: %v, err=%v", files, err)
			}
			info.DispatchID = "next"
			if _, err := a.InvokeCall(info, "js", []byte(second)); err != nil {
				t.Fatalf("next js after late reply: %v", err)
			}
			assertJSCapture(t, capture, first, second)
			for _, frame := range readCapturedFrames(t, capture) {
				if len(frame["method"]) == 0 && len(frame["result"]) > 0 {
					var approval struct{ Action string }
					if err := json.Unmarshal(frame["result"], &approval); err != nil || approval.Action != "accept" {
						t.Fatalf("post-timeout elicitation approval=%s err=%v", frame["result"], err)
					}
					return // First approval was requested only after the deadline.
				}
			}
			t.Fatal("missing elicitation approval")
		})
	}
}

func TestWorkerExitImmediatelyAfterHandshakeTriggersOnLost(t *testing.T) {
	a, _ := newTestAdapter(t, "session", "LCU_EXIT_AFTER_LIST", "1", "GORACE", "atexit_sleep_ms=0")
	lost := make(chan string, 2)
	a.opts.onLost = func(resource, lease string) { lost <- resource + ":" + lease }
	for i := range 100 {
		lease := fmt.Sprintf("lease-handshake-%d", i)
		if _, err := a.InvokeCall(CallInfo{LeaseID: lease}, "instructions", nil); err != nil {
			t.Fatalf("%s handshake: %v", lease, err)
		}
		if got := awaitLCU(t, lost); got != "desktop:lcu:"+lease {
			t.Fatalf("%s onLost=%q", lease, got)
		}
	}
	select {
	case got := <-lost:
		t.Fatalf("duplicate onLost=%q", got)
	default:
	}
}

func awaitLCU[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(15 * time.Second):
		t.Fatal("timed out waiting for LCU event")
		var zero T
		return zero
	}
}

func assertJSCapture(t *testing.T, capture string, want ...string) {
	t.Helper()
	calls := 0
	var previous uint64
	for _, frame := range readCapturedFrames(t, capture) {
		if string(frame["method"]) != `"tools/call"` {
			continue
		}
		var params struct {
			Name      string
			Arguments json.RawMessage
		}
		if err := json.Unmarshal(frame["params"], &params); err != nil {
			t.Fatal(err)
		}
		if params.Name != "js" {
			t.Fatalf("unexpected captured tools/call tool %q", params.Name)
		}
		var id uint64
		if err := json.Unmarshal(frame["id"], &id); err != nil || id <= previous || string(frame["jsonrpc"]) != `"2.0"` {
			t.Fatalf("invalid captured JSON-RPC request: %v", frame)
		}
		if calls >= len(want) || string(params.Arguments) != want[calls] {
			t.Fatalf("unexpected js request %d: %s (want %v)", calls+1, params.Arguments, want)
		}
		previous = id
		calls++
	}
	if calls != len(want) {
		t.Fatalf("captured %d js requests, want %d", calls, len(want))
	}
}
