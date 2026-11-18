package webbridge

import (
	"encoding/json"
	"os"
	"path/filepath"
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
		cmd := adapter.cmd
		adapter.mu.Unlock()
		if cmd != nil && cmd.Process != nil && cmd.Process.Pid != oldPID {
			return cmd.Process.Pid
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
		ReadyTimeout:   startupTimeout,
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
	// 首次 Start 不共用调用方的短 ReadyTimeout：慢 runner 上首次探活即使
	// 暂停点已开也可能超过 50ms。启动成功后再收紧，暂停点关闭时重启
	// waitReady 仍会失败。
	adapter.cfg.ReadyTimeout = readyTimeout
	return adapter
}

func killDaemonAndWaitRestart(t *testing.T, adapter *Adapter, lost <-chan struct {
	resource string
	leaseID  string
}, leaseID string) {
	t.Helper()
	adapter.mu.Lock()
	process := adapter.cmd.Process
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

// correctness-clear-waits-for-restart-lock：monitor 重启的 waitReady 窗口内
// ClearSession 必须堵住，等探活定局后再向新守护进程发 close_session；不能
// 读到陈旧 started=false/lastError 就失败、把隔离留死。改坏 restartProcess
// 的 startMu 会红。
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

// 暂停点在重启阶段保持关闭。首次 Start 走生产默认 ReadyTimeout，启动成功
// 后再收紧，避免慢 runner 上首次探活超时。ClearSession 必须把重启探活失败
// 原样上报，lost 记录仍在——防止修复变成吞错误放行。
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
