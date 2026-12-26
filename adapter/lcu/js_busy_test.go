package lcu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// The TCP gate is test control only. All MCP frames still use stdin/stdout.
func helperJSGate(addr string, input *json.Decoder) bool {
	conn, err := net.DialTimeout("tcp", addr, 10*time.Second)
	if err != nil {
		os.Exit(108)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(time.Minute))
	var action [1]byte
	if _, err := io.ReadFull(conn, action[:]); err != nil {
		return false
	}
	if action[0] == 'r' {
		return true
	}
	if action[0] == 'e' {
		// Prove the parent closed its stdin writer without forwarding any more
		// frames, even though this process still holds stdout and stderr open.
		var frame json.RawMessage
		if err := input.Decode(&frame); err != io.EOF {
			os.Exit(111)
		}
		if _, err := conn.Write(action[:]); err != nil {
			os.Exit(112)
		}
		_, _ = io.ReadFull(conn, action[:])
		os.Exit(0)
	}
	switch action[0] {
	case 'c':
		if os.Stdout.Close() != nil {
			os.Exit(109)
		}
	case 'm':
		if _, err := io.WriteString(os.Stdout, "}\n"); err != nil {
			os.Exit(109)
		}
	default:
		os.Exit(109)
	}
	// Acknowledge the action, but stay alive until the gate closes.
	if _, err := conn.Write(action[:]); err != nil {
		os.Exit(110)
	}
	_, _ = io.ReadFull(conn, action[:])
	return false
}

func TestJSWorkerExitAtReplyBoundary(t *testing.T) {
	data, err := os.ReadFile("testdata/macos-lcu-0.15.0/recorded_frames.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture map[string]json.RawMessage
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	recordedReply, err := json.Marshal(cloneReply(fixture["js_image_response_shape"], json.RawMessage(`1`)))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		stdout     string
		exitReady  bool
		iterations int
	}{
		{name: "stdout closes before wait", iterations: 1},
		{name: "both ready without reply", exitReady: true, iterations: 64},
		{name: "both ready with queued reply", stdout: string(recordedReply), exitReady: true, iterations: 64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				info := CallInfo{DispatchID: "exit", LeaseDir: t.TempDir()}
				for i := 0; i < tc.iterations; i++ {
					a := &Adapter{}
					s := &leaseSession{busy: true, idle: make(chan struct{})}
					c := &mcpClient{
						reader:  json.NewDecoder(strings.NewReader(tc.stdout)),
						pending: make(map[string]chan rpcReply),
						closed:  make(chan struct{}),
					}
					w := &lcuWorker{client: c, wait: make(chan struct{})}
					c.writer = jsRequestWriter(func(p []byte) (int, error) {
						const request = `{"id":1,"jsonrpc":"2.0","method":"tools/call","params":{"arguments":{"code":"first"},"name":"js"}}` + "\n"
						if string(p) != request {
							t.Fatalf("request=%q want %q", p, request)
						}
						// Run the real MCP reader before sendCall returns so reply
						// or EOF is already observable when the select begins.
						c.readLoop()
						if tc.exitReady {
							w.publishExit(nil)
						}
						return len(p), nil
					})
					result, err := a.invokeJS(info, map[string]any{"code": "first"}, 30000, s, w)
					if !tc.exitReady {
						synctest.Wait()
						select {
						case <-s.idle:
							t.Error("stdout closed but worker has not exited: lease must stay busy")
						default:
						}
						w.publishExit(nil)
					}
					awaitLCU(t, s.idle)
					if tc.stdout == "" {
						if !proto.Is(err, proto.TOOL_UNAVAILABLE) {
							t.Fatalf("iteration %d: JS error=%v want TOOL_UNAVAILABLE", i, err)
						}
						if !tc.exitReady && !strings.Contains(err.Error(), "channel closed during js: EOF") {
							t.Fatalf("JS error=%v want channel EOF, not worker exit", err)
						}
					} else if err != nil || !strings.Contains(string(result), `"text":"ok"`) {
						t.Fatalf("iteration %d: JS result=%s error=%v want recorded reply", i, result, err)
					}
				}
			})
		})
	}
}

type jsRequestWriter func([]byte) (int, error)

func (w jsRequestWriter) Write(p []byte) (int, error) { return w(p) }

func TestJSMalformedReplyWhileWorkerIsAlive(t *testing.T) {
	listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	a, capture := newTestAdapter(t, "session", "LCU_JS_GATE", listener.Addr().String())
	info := CallInfo{LeaseID: "lease-malformed", DispatchID: "malformed", LeaseDir: t.TempDir()}
	const args = `{"code":"first","timeout_ms":30000}`
	done := make(chan error, 1)
	go func() {
		_, err := a.InvokeCall(info, "js", []byte(args))
		done <- err
	}()
	if err := listener.SetDeadline(time.Now().Add(15 * time.Second)); err != nil {
		t.Fatal(err)
	}
	gate, err := listener.AcceptTCP()
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Close()
	if err := gate.SetDeadline(time.Now().Add(15 * time.Second)); err != nil {
		t.Fatal(err)
	}
	assertJSCapture(t, capture, args)
	if _, err := gate.Write([]byte{'m'}); err != nil {
		t.Fatal(err)
	}
	var ack [1]byte
	if _, err := io.ReadFull(gate, ack[:]); err != nil || ack[0] != 'm' {
		t.Fatalf("worker malformed-frame ack=%q err=%v", ack, err)
	}
	var toolErr *proto.Error
	if err := awaitLCU(t, done); !errors.As(err, &toolErr) || toolErr.Code != proto.TOOL_UNAVAILABLE ||
		!strings.Contains(toolErr.Message, "decode LCU MCP frame: invalid character '}'") || strings.Contains(toolErr.Message, "worker exited") {
		t.Fatalf("JS error=%v want TOOL_UNAVAILABLE with the MCP decode cause, not worker exit", err)
	}
	a.mu.Lock()
	s := a.sessions[info.LeaseID]
	wait, idle := s.worker.wait, s.idle
	a.mu.Unlock()
	select {
	case <-wait:
		t.Fatal("worker exited before the test released it")
	default:
	}
	if _, err := a.InvokeCall(info, "js", []byte(args)); !proto.Is(err, proto.BUSY) {
		t.Fatalf("JS while worker still holds the lease error=%v want BUSY", err)
	}
	if err := gate.Close(); err != nil {
		t.Fatal(err)
	}
	awaitLCU(t, idle)
	assertJSCapture(t, capture, args)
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
			a, capture := newTestAdapter(t, "session", "LCU_JS_GATE", listener.Addr().String())
			var waitCalls atomic.Int32
			a.jsWaitContext = func(timeoutMS int) (context.Context, context.CancelFunc) {
				if timeoutMS != 1 {
					t.Errorf("jsWaitContext timeoutMS=%d want 1", timeoutMS)
				}
				if waitCalls.Add(1) == 1 {
					return context.WithTimeout(context.Background(), 50*time.Millisecond)
				}
				return context.WithTimeout(context.Background(), time.Duration(timeoutMS+5000)*time.Millisecond)
			}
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

func helperLCULauncher(addr string) {
	// Connect first so the test can distinguish the launcher's connection
	// from the MCP child's connection after it receives the JS request.
	gate, err := net.DialTimeout("tcp", addr, 10*time.Second)
	if err != nil {
		os.Exit(113)
	}
	defer gate.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^TestLCUHelperProcess$")
	cmd.Env = append(os.Environ(), "LCU_LAUNCH_GATE=")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		os.Exit(114)
	}
	_ = gate.SetReadDeadline(time.Now().Add(time.Minute))
	var release [1]byte
	_, _ = io.ReadFull(gate, release[:])
	// Intentionally exit without waiting for the child, as in launcher loss.
}

func TestLauncherExitWithInheritedStreamsReleasesTimedOutJS(t *testing.T) {
	testLauncherExitWithInheritedStreams(t, false)
}

func TestLauncherExitWithInheritedStreamsReleasesForegroundJS(t *testing.T) {
	testLauncherExitWithInheritedStreams(t, true)
}

func testLauncherExitWithInheritedStreams(t *testing.T, foreground bool) {
	t.Helper()
	listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	a, capture := newTestAdapter(t, "session")
	addr := listener.Addr().String()
	a.cfg.Bin, _ = helperBinary(t, t.TempDir(), capture, []string{
		"LCU_LAUNCH_GATE", addr, "LCU_JS_GATE", addr,
	})
	if !foreground {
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
	lost := make(chan string, 2)
	a.opts.onLost = func(resource, lease string) { lost <- resource + ":" + lease }
	info := CallInfo{LeaseID: "lease-launcher-exit", DispatchID: "dispatch", LeaseDir: t.TempDir()}
	args := `{"code":"first","timeout_ms":1}`
	if foreground {
		args = `{"code":"first","timeout_ms":30000}`
	}
	first := make(chan error, 1)
	go func() {
		_, err := a.InvokeCall(info, "js", []byte(args))
		first <- err
	}()
	if err := listener.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	launcher, err := listener.AcceptTCP()
	if err != nil {
		t.Fatal(err)
	}
	defer launcher.Close()
	child, err := listener.AcceptTCP() // Child has captured JS and won't reply.
	if err != nil {
		t.Fatal(err)
	}
	defer child.Close()
	if !foreground {
		if err := awaitLCU(t, first); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("first JS error=%v want deadline exceeded", err)
		}
	}
	if _, err := a.InvokeCall(info, "js", []byte(args)); !proto.Is(err, proto.BUSY) {
		t.Fatalf("JS before launcher exit error=%v want BUSY", err)
	}
	key := assertJSCapture(t, capture, args)
	a.mu.Lock()
	s := a.sessions[info.LeaseID]
	idle, client := s.idle, s.worker.client
	a.mu.Unlock()
	client.pendingMu.Lock()
	_, pending := client.pending[key]
	client.pendingMu.Unlock()
	if !pending {
		t.Fatalf("JS request %s is not pending before launcher exit", key)
	}
	if err := launcher.Close(); err != nil {
		t.Fatal(err)
	}
	if got := awaitLCU(t, lost); got != "desktop:lcu:lease-launcher-exit" {
		t.Fatalf("onLost=%q", got)
	}
	if foreground {
		// The child is still gated with stdout open. The await bound is
		// shorter than the 35 s local deadline for this request.
		var toolErr *proto.Error
		if err := awaitLCU(t, first); !errors.As(err, &toolErr) || toolErr.Code != proto.TOOL_UNAVAILABLE || toolErr.Message != "lcu worker exited during js" {
			t.Fatalf("foreground JS error=%v want TOOL_UNAVAILABLE reporting worker exit", err)
		}
	}
	awaitLCU(t, idle)
	// Inspect before any follow-up write: writing to closed stdin would fail
	// the client and could clear pending even without the exit path's cleanup.
	client.pendingMu.Lock()
	_, pending = client.pending[key]
	client.pendingMu.Unlock()
	select {
	case <-client.closed:
		t.Fatal("MCP transport closed before checking exit cleanup")
	default:
	}
	if pending {
		t.Fatalf("JS request %s is still pending after launcher exit", key)
	}
	if foreground {
		if _, err := a.InvokeCall(info, "js", []byte(args)); err == nil || proto.Is(err, proto.BUSY) {
			t.Fatalf("next JS after foreground returned error=%v want worker failure, not BUSY", err)
		}
	}
	cleaned := make(chan error, 1)
	go func() { cleaned <- a.CleanupSession(info.LeaseID, resourceName) }()
	if err := awaitLCU(t, cleaned); err == nil || !strings.Contains(err.Error(), "LCU-CLEANUP-FAILED") {
		t.Fatalf("cleanup error=%v want failure while clean state is unconfirmed", err)
	}
	if err := child.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := child.Write([]byte{'e'}); err != nil {
		t.Fatal(err)
	}
	var ack [1]byte
	if _, err := io.ReadFull(child, ack[:]); err != nil || ack[0] != 'e' {
		t.Fatalf("live child did not see EOF instead of another MCP call: ack=%q err=%v", ack, err)
	}
	assertJSCapture(t, capture, args)
	select {
	case got := <-lost:
		t.Fatalf("duplicate onLost=%q", got)
	default:
	}
}

func TestWorkerExitImmediatelyAfterHandshakeTriggersOnLost(t *testing.T) {
	a, _ := newTestAdapter(t, "session", "LCU_EXIT_AFTER_LIST", "1")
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

func TestFailedWorkerHandshakeDoesNotReportLoss(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		capture := filepath.Join(dir, "frames.jsonl")
		bin, _ := helperBinary(t, dir, capture, []string{"LCU_EXIT_BEFORE_LIST_REPLY", "1"})
		lost := make(chan string, 1)
		a := &Adapter{cfg: Config{Bin: bin}}
		a.opts.onLost = func(resource, lease string) { lost <- resource + ":" + lease }
		w, err := a.startWorker(&leaseSession{leaseID: "failed-handshake"}, true)
		if w != nil || !errors.Is(err, io.EOF) || !strings.Contains(err.Error(), "LCU MCP startup handshake") {
			t.Fatalf("startWorker returned worker=%v error=%v, want handshake EOF", w != nil, err)
		}
		frames := readCapturedFrames(t, capture)
		if len(frames) == 0 || string(frames[len(frames)-1]["method"]) != `"tools/list"` {
			t.Fatalf("worker did not capture tools/list before exiting: %v", frames)
		}
		// startWorker has waited for process exit; let any incorrectly started
		// onLost observer run before checking that no notification was sent.
		synctest.Wait()
		select {
		case got := <-lost:
			t.Fatalf("failed handshake reported resource loss: %s", got)
		default:
		}
	})
}

func TestInvokeJSDefaultWaitTimeoutBoundary(t *testing.T) {
	for _, tc := range []struct {
		name      string
		timeoutMS int
	}{
		{name: "minimum timeout", timeoutMS: 1},
		{name: "custom timeout", timeoutMS: 1234},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := &Adapter{}
				s := &leaseSession{busy: true, idle: make(chan struct{})}
				c := &mcpClient{
					writer:  jsRequestWriter(func(p []byte) (int, error) { return len(p), nil }),
					pending: make(map[string]chan rpcReply),
					closed:  make(chan struct{}),
				}
				w := &lcuWorker{client: c, wait: make(chan struct{})}
				done := make(chan error, 1)
				go func() {
					_, err := a.invokeJS(CallInfo{DispatchID: "default-timeout", LeaseDir: t.TempDir()}, map[string]any{"code": "wait"}, tc.timeoutMS, s, w)
					done <- err
				}()
				time.Sleep(time.Duration(tc.timeoutMS+4999) * time.Millisecond)
				synctest.Wait()
				select {
				case err := <-done:
					t.Fatalf("invokeJS returned early at timeout_ms+4999ms: %v", err)
				default:
				}
				time.Sleep(time.Millisecond)
				synctest.Wait()
				select {
				case err := <-done:
					if !errors.Is(err, context.DeadlineExceeded) {
						t.Fatalf("invokeJS error=%v want context.DeadlineExceeded", err)
					}
				default:
					t.Fatal("invokeJS did not time out at timeout_ms+5000ms")
				}
				w.publishExit(nil)
				synctest.Wait()
				select {
				case <-s.idle:
				default:
					t.Fatal("lease stayed busy after worker exit")
				}
			})
		})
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

func assertJSCapture(t *testing.T, capture string, want ...string) string {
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
	return strconv.FormatUint(previous, 10)
}
