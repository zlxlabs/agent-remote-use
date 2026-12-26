package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/client"
	"github.com/zlxlabs/agent-remote-use/internal/tlspin"
	"github.com/zlxlabs/agent-remote-use/node"
)

type lifecycleMutex struct {
	mu         sync.Mutex
	held       bool
	acquires   int
	releaseErr error
}

func (f *lifecycleMutex) acquire(string) (func() error, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.acquires++
	if f.held {
		return nil, errLifecycleBusy
	}
	f.held = true
	return func() error {
		f.mu.Lock()
		f.held = false
		f.mu.Unlock()
		return f.releaseErr
	}, nil
}

func restoreLifecycleHooks(t *testing.T) {
	t.Helper()
	al, hn, rc, lp, ad, st := acquireLifecycleLock, holdNodeAdmissionLock, recheckTaskParentAfterLock, leavePauseAfterReadToken, nodeLockAdmissionEnabled, startTaskRunFn
	t.Cleanup(func() {
		acquireLifecycleLock, holdNodeAdmissionLock, recheckTaskParentAfterLock = al, hn, rc
		leavePauseAfterReadToken, nodeLockAdmissionEnabled, startTaskRunFn = lp, ad, st
	})
}

func captureStderr(t *testing.T) (*strings.Builder, func()) {
	t.Helper()
	var b strings.Builder
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = w
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(&b, r)
		close(done)
	}()
	return &b, func() {
		os.Stderr = old
		_ = w.Close()
		<-done
		_ = r.Close()
	}
}

func withStdin(t *testing.T, body string) func() {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdin
	os.Stdin = r
	go func() {
		_, _ = io.WriteString(w, body)
		_ = w.Close()
	}()
	return func() {
		os.Stdin = old
		_ = r.Close()
	}
}

func mustJoinInvite(t *testing.T, addr, pin string) string {
	t.Helper()
	s, err := client.EncodeInvite(client.Invite{
		Addrs: []string{addr}, Pin: pin, PairingID: "p_life", Secret: "s_life",
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestLeavePauseBlocksJoinZeroHTTP(t *testing.T) {
	restoreLifecycleHooks(t)
	lock := &lifecycleMutex{}
	acquireLifecycleLock = lock.acquire
	dir := t.TempDir()
	config, _ := prepareLeaveConfig(t, dir, "tok")
	paused, resume := make(chan struct{}), make(chan struct{})
	leavePauseAfterReadToken = func() { close(paused); <-resume }
	home := t.TempDir()
	leaveDone := make(chan int, 1)
	go func() {
		leaveDone <- runLeaveWithDeps([]string{"--config", config}, leaveDeps{
			goos: "linux", home: func() (string, error) { return home, nil },
			runner: &leaveTestRunner{},
			remove: func(string, string, string) error { return nil },
		}, io.Discard, io.Discard)
	}()
	t.Cleanup(func() {
		// Keep leave paused through the assertions; once resumed it can remove node.json.
		close(resume)
		select {
		case <-leaveDone:
		case <-time.After(5 * time.Second):
			t.Fatal("leave did not finish")
		}
	})
	select {
	case <-paused:
	case <-time.After(5 * time.Second):
		t.Fatal("leave did not pause after reading token")
	}
	hits := 0
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits++ }))
	t.Cleanup(srv.Close)
	sum := sha256.Sum256(srv.Certificate().RawSubjectPublicKeyInfo)
	pin := tlspin.PinPrefix + hex.EncodeToString(sum[:])
	restoreStdin := withStdin(t, mustJoinInvite(t, srv.URL, pin))
	errBuf, restoreErr := captureStderr(t)
	code := runJoin([]string{"--data-dir", dir, "--device-name", "busy", "--no-service"})
	restoreErr()
	restoreStdin()
	if code != 1 || !strings.Contains(errBuf.String(), "node-lifecycle-busy") {
		t.Fatalf("join code=%d stderr=%q, want node-lifecycle-busy", code, errBuf.String())
	}
	if hits != 0 {
		t.Fatalf("http hits=%d, want 0", hits)
	}
	if _, err := os.Stat(config); err != nil {
		t.Fatalf("leave materials lost while join was busy: %v", err)
	}
}

func TestJoinCollectHoldsLifecycleLockBlocksLeave(t *testing.T) {
	restoreLifecycleHooks(t)
	lock := &lifecycleMutex{}
	acquireLifecycleLock = lock.acquire
	dir := t.TempDir()
	config, tokenPath := prepareLeaveConfig(t, dir, "keep-me")
	oldCfg, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	var redeem, collect int32
	hang := make(chan struct{})
	collectStarted := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/pair/redeem", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&redeem, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"state":"pending"}`))
	})
	mux.HandleFunc("/v1/pair/collect", func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&collect, 1)
		select {
		case <-collectStarted:
		default:
			close(collectStarted)
		}
		<-hang
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"state":"approved","device":"dev","node_token":"tok"}`))
	})
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	sum := sha256.Sum256(srv.Certificate().RawSubjectPublicKeyInfo)
	pin := tlspin.PinPrefix + hex.EncodeToString(sum[:])
	restoreStdin := withStdin(t, mustJoinInvite(t, srv.URL, pin))
	joinDone := make(chan int, 1)
	var releaseOnce sync.Once
	releaseJoin := func() { releaseOnce.Do(func() { close(hang) }) }
	t.Cleanup(func() {
		defer restoreStdin()
		releaseJoin()
		select {
		case <-joinDone:
		case <-time.After(5 * time.Second):
			t.Error("join did not finish during cleanup")
		}
	})
	go func() {
		defer close(joinDone)
		joinDone <- runJoin([]string{"--data-dir", dir, "--device-name", "hold", "--no-service"})
	}()
	select {
	case <-collectStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("join did not reach collect")
	}
	var stderr strings.Builder
	code := runLeaveWithDeps([]string{"--config", config}, leaveDeps{
		goos: "linux", home: func() (string, error) { return t.TempDir(), nil },
		runner: &leaveTestRunner{},
		remove: func(string, string, string) error {
			t.Error("leave must not call remote while join holds lifecycle lock")
			return nil
		},
	}, io.Discard, &stderr)
	if code != 1 || !strings.Contains(stderr.String(), "node-lifecycle-busy") {
		t.Fatalf("leave code=%d stderr=%q, want node-lifecycle-busy", code, stderr.String())
	}
	got, err := os.ReadFile(config)
	if err != nil || string(got) != string(oldCfg) {
		t.Fatalf("config changed while leave was busy: %v", err)
	}
	if _, err := os.Stat(tokenPath); err != nil {
		t.Fatalf("token lost while leave was busy: %v", err)
	}
	if atomic.LoadInt32(&redeem) != 1 || atomic.LoadInt32(&collect) < 1 {
		t.Fatalf("redeem=%d collect=%d", redeem, collect)
	}
	releaseJoin()
	select {
	case <-joinDone:
	case <-time.After(5 * time.Second):
		t.Fatal("join did not finish")
	}
}

func TestRunNodeDoesNotReleaseAdmissionLock(t *testing.T) {
	restoreLifecycleHooks(t)
	nodeLockAdmissionEnabled = true
	releases := 0
	holdNodeAdmissionLock = func(string) error {
		heldNodeLockRelease = func() error { releases++; return nil }
		return nil
	}
	dir := t.TempDir()
	cfg := filepath.Join(dir, node.NodeConfigFilename)
	if err := os.WriteFile(cfg, []byte("not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	errBuf, restoreErr := captureStderr(t)
	code := runNode([]string{"run", "--config", cfg})
	restoreErr()
	if code == 0 {
		t.Fatalf("runNode succeeded on bad config: %s", errBuf.String())
	}
	if releases != 0 {
		t.Fatalf("admission release called %d times after runNode returned", releases)
	}
}

func TestRawDataDirAdmissionLockAndSealZeroHTTP(t *testing.T) {
	restoreLifecycleHooks(t)
	nodeLockAdmissionEnabled = true
	dir := t.TempDir()
	t.Run("lock held", func(t *testing.T) {
		holdNodeAdmissionLock = func(string) error { return errNodeLockHeld }
		errBuf, restoreErr := captureStderr(t)
		code := runNode([]string{"run", "--data-dir", dir, "--token", "tok", "--device", "d",
			"--gateway", "https://127.0.0.1:1", "--gateway-pin", "sha256:" + strings.Repeat("ab", 32)})
		restoreErr()
		if code != 1 || !strings.Contains(errBuf.String(), "node-admission-denied") {
			t.Fatalf("code=%d stderr=%q, want admission-denied", code, errBuf.String())
		}
	})
	t.Run("seal present", func(t *testing.T) {
		holdNodeAdmissionLock = func(string) error { return nil }
		if err := os.WriteFile(filepath.Join(dir, node.NodeTokenFilename)+node.NodeTokenLeavingSuffix, []byte("sealed"), 0o600); err != nil {
			t.Fatal(err)
		}
		errBuf, restoreErr := captureStderr(t)
		code := runNode([]string{"run", "--data-dir", dir, "--token", "tok", "--device", "d",
			"--gateway", "https://127.0.0.1:1", "--gateway-pin", "sha256:" + strings.Repeat("ab", 32)})
		restoreErr()
		if code != 1 || !strings.Contains(errBuf.String(), "node-admission-denied") ||
			!strings.Contains(errBuf.String(), "admission token revoked") {
			t.Fatalf("code=%d stderr=%q, want seal denial", code, errBuf.String())
		}
	})
}

func TestTaskParentRecheckAfterLockRejects(t *testing.T) {
	restoreLifecycleHooks(t)
	nodeLockAdmissionEnabled = true
	locked := false
	holdNodeAdmissionLock = func(string) error { locked = true; return nil }
	startTaskRunFn = func(string) (context.Context, error) { return context.Background(), nil }
	recheckTaskParentAfterLock = func() error {
		if !locked {
			t.Error("parent recheck ran before admission lock")
		}
		return simpleErr("task-parent-unavailable: parent process already exited")
	}
	dir := t.TempDir()
	cfg := filepath.Join(dir, node.NodeConfigFilename)
	if err := os.WriteFile(cfg, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	errBuf, restoreErr := captureStderr(t)
	code := runNode([]string{"run", "--from-task", "--config", cfg})
	restoreErr()
	if code != 1 || !strings.Contains(errBuf.String(), "task-parent-unavailable") {
		t.Fatalf("code=%d stderr=%q, want task-parent-unavailable", code, errBuf.String())
	}
	if _, err := os.ReadFile(cfg); err != nil {
		t.Fatal(err)
	}
}

func TestLifecycleReleaseErrorAffectsJoinExit(t *testing.T) {
	restoreLifecycleHooks(t)
	lock := &lifecycleMutex{releaseErr: simpleErr("unlock failed")}
	acquireLifecycleLock = lock.acquire
	dir := t.TempDir()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "nope", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	sum := sha256.Sum256(srv.Certificate().RawSubjectPublicKeyInfo)
	pin := tlspin.PinPrefix + hex.EncodeToString(sum[:])
	restoreStdin := withStdin(t, mustJoinInvite(t, srv.URL, pin))
	errBuf, restoreErr := captureStderr(t)
	code := runJoin([]string{"--data-dir", dir, "--device-name", "x", "--no-service"})
	restoreErr()
	restoreStdin()
	if code != 1 || !strings.Contains(errBuf.String(), "unlock failed") {
		t.Fatalf("code=%d stderr=%q, want unlock failed", code, errBuf.String())
	}
}

type simpleErr string

func (e simpleErr) Error() string { return string(e) }
