package webbridge

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func waitNewProcessPID(t *testing.T, adapter *Adapter, oldPID int) int {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for {
		adapter.mu.Lock()
		process := adapter.process
		adapter.mu.Unlock()
		if process != nil && process.cmd.Process.Pid != oldPID {
			return process.cmd.Process.Pid
		}
		select {
		case <-deadline.C:
			t.Fatalf("new WebBridge process did not appear (old pid=%d)", oldPID)
			return 0
		case <-tick.C:
		}
	}
}

func startGatedFakeAdapter(t *testing.T, readyTimeout time.Duration, onLost func(string, string)) *Adapter {
	t.Helper()
	adapter, err := New(Config{
		DataDir:        t.TempDir(),
		Profile:        Profile{Name: "work", Port: 0, Command: os.Args[0], Args: []string{"-test.run=^TestWebBridgeFakeDaemonProcess$", "--", "--addr", "127.0.0.1:{port}"}},
		CheckInterval:  10 * time.Millisecond,
		ReadyTimeout:   readyTimeout,
		ReadyPollEvery: 5 * time.Millisecond,
		OnLost:         onLost,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := adapter.Close(); err != nil {
			t.Errorf("stop fake WebBridge: %v", err)
		}
	})
	if err := adapter.Start(); err != nil {
		t.Fatal(err)
	}
	waitAdapterAvailable(t, adapter)
	return adapter
}

func killDaemonAndWaitRestart(t *testing.T, adapter *Adapter, lost <-chan struct {
	resource string
	leaseID  string
}, leaseID string) {
	t.Helper()
	adapter.mu.Lock()
	process := adapter.process.cmd.Process
	oldPID := process.Pid
	adapter.mu.Unlock()
	if err := process.Kill(); err != nil {
		t.Fatal(err)
	}
	select {
	case event := <-lost:
		if event.resource != "browser:webbridge:work" || event.leaseID != leaseID {
			t.Fatalf("loss event=(%q,%q) want (browser:webbridge:work,%s)", event.resource, event.leaseID, leaseID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("daemon loss was not reported")
	}
	waitNewProcessPID(t, adapter, oldPID)
}

// ClearSession alone waits for the new generation to become ready before
// sending close_session. During the same window Health/Invoke must not wait.
func TestClearSessionWaitsForRestartReadyThenClosesSession(t *testing.T) {
	gate := filepath.Join(t.TempDir(), "status.ready")
	if err := os.WriteFile(gate, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	capture := filepath.Join(t.TempDir(), "request.json")
	t.Setenv("ARU_TEST_WEBBRIDGE_HELPER", "1")
	t.Setenv("ARU_TEST_WEBBRIDGE_CAPTURE", capture)
	t.Setenv("ARU_TEST_WEBBRIDGE_STATUS_GATE", gate)
	lost := make(chan struct {
		resource string
		leaseID  string
	}, 1)
	adapter := startGatedFakeAdapter(t, 5*time.Second, func(resource, leaseID string) {
		lost <- struct {
			resource string
			leaseID  string
		}{resource, leaseID}
	})
	adapter.LeaseGranted("L-hold")
	if err := os.Remove(gate); err != nil {
		t.Fatal(err)
	}
	killDaemonAndWaitRestart(t, adapter, lost, "L-hold")
	_ = os.Remove(capture)

	done := make(chan error, 1)
	go func() { done <- adapter.ClearSession("L-hold", "browser:webbridge:work") }()
	select {
	case err := <-done:
		t.Fatalf("ClearSession returned before status gate opened: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	if err := os.WriteFile(gate, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ClearSession after restart settled: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ClearSession did not return after status gate opened")
	}
	body, err := os.ReadFile(capture)
	if err != nil {
		t.Fatalf("new daemon did not receive close_session: %v", err)
	}
	var received struct {
		Action  string `json:"action"`
		Session string `json:"session"`
	}
	if err := json.Unmarshal(body, &received); err != nil {
		t.Fatalf("actual POST /command body=%s: %v", body, err)
	}
	if received.Action != "close_session" || received.Session != "L-hold:work" {
		t.Fatalf("new daemon payload action=%q session=%q want close_session L-hold:work", received.Action, received.Session)
	}
}

// A closed status gate times out the administrator's wait, not the daemon.
// The old lease must remain lost until an actual close_session succeeds.
func TestClearSessionKeepsLostWhenRestartHealthFails(t *testing.T) {
	gate := filepath.Join(t.TempDir(), "status.ready")
	if err := os.WriteFile(gate, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ARU_TEST_WEBBRIDGE_HELPER", "1")
	t.Setenv("ARU_TEST_WEBBRIDGE_CAPTURE", filepath.Join(t.TempDir(), "request.json"))
	t.Setenv("ARU_TEST_WEBBRIDGE_STATUS_GATE", gate)
	lost := make(chan struct {
		resource string
		leaseID  string
	}, 1)
	adapter := startGatedFakeAdapter(t, 50*time.Millisecond, func(resource, leaseID string) {
		lost <- struct {
			resource string
			leaseID  string
		}{resource, leaseID}
	})
	adapter.LeaseGranted("L-fail")
	if err := os.Remove(gate); err != nil {
		t.Fatal(err)
	}
	killDaemonAndWaitRestart(t, adapter, lost, "L-fail")

	err := adapter.ClearSession("L-fail", "browser:webbridge:work")
	if err == nil {
		t.Fatal("ClearSession must report restart health failure, got nil")
	}
	if !proto.Is(err, proto.TOOL_UNAVAILABLE) {
		t.Fatalf("ClearSession error=%v want TOOL_UNAVAILABLE", err)
	}
	adapter.mu.Lock()
	_, stillLost := adapter.lost["L-fail:work"]
	adapter.mu.Unlock()
	if !stillLost {
		t.Fatal("session must stay marked lost when restart health check fails")
	}
}

type daemonFailureLog chan string

func (l daemonFailureLog) Write(p []byte) (int, error) {
	if line := string(p); strings.Contains(line, "webbridge-daemon-failed") {
		select {
		case l <- line:
		default:
		}
	}
	return len(p), nil
}

func captureDaemonFailureLog(t *testing.T) daemonFailureLog {
	t.Helper()
	lines := make(daemonFailureLog, 32)
	previous := log.Writer()
	log.SetOutput(lines)
	t.Cleanup(func() { log.SetOutput(previous) })
	return lines
}

func (l daemonFailureLog) expect(t *testing.T, fields ...string) string {
	t.Helper()
	select {
	case line := <-l:
		for _, field := range fields {
			if !strings.Contains(line, field) {
				t.Fatalf("missing %q in diagnostic %q", field, line)
			}
		}
		return line
	case <-time.After(3 * time.Second):
		t.Fatal("no WebBridge failure diagnostic")
		return ""
	}
}

func TestSupervisorRecoversAfterInitialSpawnFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("executable symlink fixture is unix-only")
	}
	lines := captureDaemonFailureLog(t)
	command := filepath.Join(t.TempDir(), "daemon")
	t.Setenv("ARU_TEST_WEBBRIDGE_HELPER", "1")
	a, err := New(Config{DataDir: t.TempDir(), CheckInterval: 50 * time.Millisecond,
		Profile: Profile{Name: "work", Command: command, Args: webBridgeFakeArgs()}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	if err := a.Start(); err != nil {
		t.Fatalf("Start treated a transient spawn failure as permanent: %v", err)
	}
	lines.expect(t, "reason=spawn_not_found", "retry_in=50ms")
	if err := a.Health(); !proto.Is(err, proto.TOOL_UNAVAILABLE) {
		t.Fatalf("health during spawn failure = %v", err)
	}
	if err := os.Symlink(os.Args[0], command); err != nil {
		t.Fatal(err)
	}
	waitAdapterAvailable(t, a)
}

type statusProbeTransport struct {
	armed atomic.Bool
	count atomic.Int32
	third chan struct{}
}

func (p *statusProbeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Path == "/status" && p.armed.Load() && p.count.Add(1) == 3 {
		close(p.third)
	}
	return http.DefaultTransport.RoundTrip(r)
}

func TestSupervisorBoundsExitDiagnosticsAndBackoff(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sh and inherited pipe fixture is unix-only")
	}
	gate := filepath.Join(t.TempDir(), "ready")
	script := `if [ ! -f "$1" ]; then
		(sleep 8) &
		printf '%5000s\n' 'private-param' >&2
		printf 'EADDRINUSE token=private-param\n' >&2
		exit 23
	fi
	shift
	exec "$@"`
	t.Setenv("ARU_TEST_WEBBRIDGE_HELPER", "1")
	for _, interval := range []time.Duration{100 * time.Millisecond, time.Hour} {
		t.Run(interval.String(), func(t *testing.T) {
			lines := captureDaemonFailureLog(t)
			probes := &statusProbeTransport{third: make(chan struct{})}
			a, err := New(Config{DataDir: t.TempDir(), CheckInterval: interval, Client: &http.Client{Transport: probes},
				Profile: Profile{Name: "work", Command: "sh", Args: append([]string{"-c", script, "daemon", gate, os.Args[0]}, webBridgeFakeArgs()...)}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = a.Close() })
			if err := a.Start(); err != nil {
				t.Fatal(err)
			}
			for _, delay := range []time.Duration{min(interval, 60*time.Second), 2 * interval, 4 * interval} {
				line := lines.expect(t, "reason=exit", "exit_code=23", `signal="none"`, "stderr=address_in_use", "stderr_bytes=4096", "stderr_truncated=true", "retry_in="+delay.String())
				if strings.Contains(line, "private-param") || len(line) > 512 {
					t.Fatalf("diagnostic disclosed raw or unbounded stderr (length=%d)", len(line))
				}
				if interval == time.Hour {
					done := make(chan error, 1)
					go func() { done <- a.Close() }()
					select {
					case err := <-done:
						if err != nil {
							t.Fatal(err)
						}
					case <-time.After(time.Second):
						t.Fatal("Close did not interrupt the capped backoff")
					}
					return
				}
			}
			if err := os.WriteFile(gate, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			waitAdapterAvailable(t, a)
			probes.armed.Store(true)
			if err := os.Remove(gate); err != nil {
				t.Fatal(err)
			}
			select {
			case <-probes.third:
			case <-time.After(5 * time.Second):
				t.Fatal("supervisor did not enter third status probe")
			}
			p, err := a.readyProcess()
			if err != nil {
				t.Fatal(err)
			}
			if err := p.cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			lines.expect(t, "exit_code=-1", `signal="killed"`, "retry_in=100ms")
		})
	}
}

func TestSupervisorConcurrentColdCallersAndClose(t *testing.T) {
	t.Setenv("ARU_TEST_WEBBRIDGE_HELPER", "1")
	t.Setenv("ARU_TEST_WEBBRIDGE_STATUS_GATE", filepath.Join(t.TempDir(), "closed"))
	a, err := New(Config{DataDir: t.TempDir(), ReadyTimeout: 5 * time.Second,
		Profile: Profile{Name: "work", Command: os.Args[0], Args: webBridgeFakeArgs(), Slots: slotsOf(4)}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	for _, fn := range []func() error{a.Health, func() error {
		_, err := a.Invoke("screenshot", []byte(`{"session":"L1:work#1"}`))
		return err
	}} {
		if err := fn(); !proto.Is(err, proto.TOOL_UNAVAILABLE) {
			t.Fatalf("before explicit Start: %v", err)
		}
	}
	a.mu.Lock()
	spawned := a.supervised
	a.mu.Unlock()
	if spawned {
		t.Fatal("Health or Invoke started the supervisor")
	}
	var wg sync.WaitGroup
	for i, slot := range OpenSlots(a) {
		wg.Go(func() {
			if err := slot.Start(); err != nil {
				t.Error(err)
			}
			if err := slot.Health(); !proto.Is(err, proto.TOOL_UNAVAILABLE) {
				t.Errorf("cold Health: %v", err)
			}
			params := fmt.Appendf(nil, `{"session":"L1:work#%d"}`, i+1)
			if _, err := slot.Invoke("screenshot", params); !proto.Is(err, proto.TOOL_UNAVAILABLE) {
				t.Errorf("cold Invoke: %v", err)
			}
		})
	}
	calls := make(chan struct{})
	go func() { wg.Wait(); close(calls) }()
	select {
	case <-calls:
	case <-time.After(time.Second):
		t.Fatal("cold Start, Health or Invoke waited for status")
	}
	waitNewProcessPID(t, a, 0)
	clear := make(chan error, 1)
	go func() { clear <- OpenSlots(a)[0].ClearSession("L1", "browser:webbridge:work#1") }()
	select {
	case err := <-clear:
		t.Fatalf("ClearSession returned before Close: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	for range 8 {
		wg.Go(func() { _ = a.Close() })
		wg.Go(func() {
			_ = a.Start()
			_ = a.Health()
			_, _ = a.Invoke("screenshot", []byte(`{"session":"L1:work#1"}`))
		})
	}
	closed := make(chan struct{})
	go func() { wg.Wait(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("concurrent Close did not reap the cold daemon")
	}
	select {
	case err := <-clear:
		if !proto.Is(err, proto.TOOL_UNAVAILABLE) {
			t.Fatalf("ClearSession after Close: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Close did not interrupt ClearSession")
	}
	a.mu.Lock()
	reaped := a.process.cmd.ProcessState != nil
	a.mu.Unlock()
	if !reaped {
		t.Fatal("Close returned before the daemon was reaped")
	}
}
