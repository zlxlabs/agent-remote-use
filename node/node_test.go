package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/proto"
)

type stallInv struct {
	enter, rel chan struct{}
}

func (s *stallInv) Invoke(string, []byte) ([]byte, error) {
	s.enter <- struct{}{}
	<-s.rel
	return []byte(`{"n":1}`), nil
}

type okInv struct{}

func (okInv) Invoke(string, []byte) ([]byte, error) { return []byte(`{"n":2}`), nil }

func TestCallDoesNotBlockReadLoop(t *testing.T) {
	enter, rel := make(chan struct{}, 1), make(chan struct{})
	ready := make(chan *websocket.Conn, 1)
	stop := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/node/ws", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer c.Close(websocket.StatusNormalClosure, "")
		c.SetReadLimit(proto.MaxWSMessage)
		var hello proto.WSMessage
		if err := readWS(r.Context(), c, &hello); err != nil {
			return
		}
		if err := writeWS(c, proto.WSMessage{Type: "hello_ok", ProtocolVersion: proto.ProtocolVersion}); err != nil {
			return
		}
		select {
		case ready <- c:
		case <-r.Context().Done():
			return
		}
		select {
		case <-stop:
		case <-r.Context().Done():
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	connected := make(chan struct{}, 1)
	n, err := New(Config{
		GatewayURL: srv.URL, Token: "t", Device: "mac1", Connected: connected,
		Adapters: map[string]Invoker{"echo": &stallInv{enter: enter, rel: rel}, "echo2": okInv{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = n.Run(ctx) }()
	var conn *websocket.Conn
	select {
	case conn = <-ready:
	case <-time.After(10 * time.Second):
		t.Fatal("ws")
	}
	select {
	case <-connected:
	case <-time.After(10 * time.Second):
		t.Fatal("hello")
	}
	t.Cleanup(func() { close(stop) })
	mustWrite := func(msg proto.WSMessage) {
		t.Helper()
		if err := writeWS(conn, msg); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite(proto.WSMessage{Type: "lease_update", Op: "grant", Lease: &proto.LeaseWire{ID: "L1", Device: "mac1", Resource: "echo"}})
	mustWrite(proto.WSMessage{Type: "call", CallID: "c1", DispatchID: "d1", LeaseID: "L1", Resource: "echo", Tool: "echo", Params: json.RawMessage(`{}`)})
	select {
	case <-enter:
	case <-time.After(10 * time.Second):
		t.Fatal("first invoke")
	}
	mustWrite(proto.WSMessage{Type: "lease_update", Op: "grant", Lease: &proto.LeaseWire{ID: "L2", Device: "mac1", Resource: "echo2"}})
	mustWrite(proto.WSMessage{Type: "call", CallID: "c2", DispatchID: "d2", LeaseID: "L2", Resource: "echo2", Tool: "echo", Params: json.RawMessage(`{}`)})
	readCtx, readCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer readCancel()
	var got proto.WSMessage
	if err := readWS(readCtx, conn, &got); err != nil {
		t.Fatalf("want c2 result, got %v", err)
	}
	if got.CallID != "c2" || got.Status != proto.CallSucceeded {
		t.Fatalf("want c2 SUCCEEDED, got call_id=%s status=%s error=%s", got.CallID, got.Status, got.Error)
	}
	close(rel)
	readCtx2, cancel2 := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel2()
	var first proto.WSMessage
	if err := readWS(readCtx2, conn, &first); err != nil {
		t.Fatal(err)
	}
	if first.CallID != "c1" || first.Status != proto.CallSucceeded {
		t.Fatalf("want c1 SUCCEEDED, got call_id=%s status=%s", first.CallID, first.Status)
	}
}

// correctness-adapter-events-drop-on-ws-error：资源丢失事件在 WS 写失败时
// 必须保留到重连后按原序发出，且生产者永不阻塞。旧实现把失败事件塞回
// channel 尾部（重连后乱序），生产者在 channel 满时会永久阻塞。
// 改坏 writeAdapterEvents 的保留/重排或 reportWebBridgeLost 的阻塞会红。
func TestAdapterEventsRetainedUntilReconnect(t *testing.T) {
	h := newNodeHarness(t, t.TempDir())
	h.n.reportWebBridgeLost("browser:webbridge:work", "L1")
	h.n.reportWebBridgeLost("browser:webbridge:work", "L2")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	writes := 0
	var delivered []string
	write := func(msg proto.WSMessage) error {
		writes++
		if writes == 1 {
			return errors.New("ws gone")
		}
		delivered = append(delivered, msg.LeaseID)
		if len(delivered) == 2 {
			cancel()
		}
		return nil
	}
	// 断连的会话：首笔事件写失败后 writer 随会话结束。
	h.n.writeAdapterEvents(ctx, write)
	// 重连：新会话的 writer 把保留的事件按原序补发。
	h.n.writeAdapterEvents(ctx, write)
	if len(delivered) != 2 || delivered[0] != "L1" || delivered[1] != "L2" {
		t.Fatalf("events must be retained across a write failure and resent in order, got %v (writes=%d)", delivered, writes)
	}
}

func TestResourceLostReportNeverBlocks(t *testing.T) {
	h := newNodeHarness(t, t.TempDir())
	done := make(chan struct{})
	go func() {
		defer close(done)
		// 超过旧 channel 容量（32）：生产者在断连且无人消费时也不得阻塞。
		for i := 0; i < 40; i++ {
			h.n.reportWebBridgeLost("browser:webbridge:work", fmt.Sprintf("L%d", i))
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("resource-lost report blocked; events must queue without blocking the producer")
	}
}

func TestRunClassifiesWebsocketHandshakeAuthReject(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		body     string
		wantAuth bool
	}{
		{
			name:     "401 unauthorized json",
			status:   http.StatusUnauthorized,
			body:     mustJSONError(t, proto.NewError(proto.UNAUTHORIZED, "revoked token")),
			wantAuth: true,
		},
		{
			name:   "bare 401",
			status: http.StatusUnauthorized,
		},
		{
			name:   "401 non-json",
			status: http.StatusUnauthorized,
			body:   "unauthorized",
		},
		{
			name:   "401 other json",
			status: http.StatusUnauthorized,
			body:   mustJSONError(t, proto.NewError(proto.INTERNAL, "boom")),
		},
		{
			name:   "500 unauthorized json",
			status: http.StatusInternalServerError,
			body:   mustJSONError(t, proto.NewError(proto.UNAUTHORIZED, "revoked token")),
		},
		{
			name:   "401 truncated unauthorized prefix",
			status: http.StatusUnauthorized,
			body:   paddedAuthBody(t, 1024, "!"),
		},
		{
			name:     "401 unauthorized json padded 1024",
			status:   http.StatusUnauthorized,
			body:     paddedAuthBody(t, 1024, ""),
			wantAuth: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hit := make(chan struct{}, 8)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/node/ws" {
					http.NotFound(w, r)
					return
				}
				select {
				case hit <- struct{}{}:
				default:
				}
				if tc.body != "" {
					w.Header().Set("Content-Type", "application/json")
				}
				w.WriteHeader(tc.status)
				if tc.body != "" {
					_, _ = w.Write([]byte(tc.body))
				}
			}))
			t.Cleanup(srv.Close)
			n, err := New(Config{GatewayURL: srv.URL, Token: "tok", Device: "d1"})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			errCh := make(chan error, 1)
			go func() { errCh <- n.Run(ctx) }()
			if tc.wantAuth {
				select {
				case runErr := <-errCh:
					if !proto.Is(runErr, proto.UNAUTHORIZED) {
						t.Fatalf("Run err=%v want UNAUTHORIZED", runErr)
					}
				case <-time.After(2 * time.Second):
					cancel()
					t.Fatal("Run did not exit on UNAUTHORIZED handshake")
				}
				return
			}
			for i := 0; i < 2; i++ {
				select {
				case <-hit:
				case runErr := <-errCh:
					t.Fatalf("Run exited before two handshake attempts: %v", runErr)
				case <-time.After(2 * time.Second):
					t.Fatal("gateway did not see handshake attempts")
				}
			}
			cancel()
			select {
			case runErr := <-errCh:
				if proto.Is(runErr, proto.UNAUTHORIZED) {
					t.Fatalf("non-contract handshake mapped to UNAUTHORIZED: %v", runErr)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("Run did not return after cancel")
			}
		})
	}
}

func TestRunNetworkDialErrorIsNotUnauthorized(t *testing.T) {
	n, err := New(Config{GatewayURL: "http://127.0.0.1:1", Token: "tok", Device: "d1"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	runErr := n.Run(ctx)
	if proto.Is(runErr, proto.UNAUTHORIZED) {
		t.Fatalf("network dial error mapped to UNAUTHORIZED: %v", runErr)
	}
}

func mustJSONError(t *testing.T, pe *proto.Error) string {
	t.Helper()
	raw, err := json.Marshal(pe)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw) + "\n"
}

func paddedAuthBody(t *testing.T, n int, extra string) string {
	t.Helper()
	s := mustJSONError(t, proto.NewError(proto.UNAUTHORIZED, "revoked token"))
	if n < len(s) {
		t.Fatal(n)
	}
	return s + strings.Repeat(" ", n-len(s)) + extra
}

func TestBareAndNonJSON401KeepDialErr(t *testing.T) {
	for _, body := range []string{"", "unauthorized"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(body))
		}))
		_, resp, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
		srv.Close()
		if err == nil || !strings.Contains(err.Error(), "got 401") || websocketAuthenticationRejected(resp, err) != err {
			t.Fatalf("body=%q err=%v", body, err)
		}
	}
}

func TestHandshakeUnknownLengthAtCapKeepsDialErr(t *testing.T) {
	d := errors.New("expected handshake response status code 101 but got 401")
	r := &http.Response{StatusCode: http.StatusUnauthorized, Body: io.NopCloser(strings.NewReader(paddedAuthBody(t, 1024, ""))), ContentLength: -1}
	if websocketAuthenticationRejected(r, d) != d {
		t.Fatal("unknown-length cap must keep dialErr")
	}
}

// 父进程正常退出传入真实 cancel(nil) 后，清理成功只返回 context.Canceled；
// 适配器清理失败必须与取消错误同时保留。
func TestRunCancelAfterParentExit(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(nil)
	if cause := context.Cause(ctx); cause != context.Canceled {
		t.Fatalf("cancel(nil) cause = %v, want context.Canceled", cause)
	}
	newNode := func(adapters map[string]Invoker) *Node {
		n, err := New(Config{GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "d", Adapters: adapters})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if err := newNode(nil).Run(ctx); err != context.Canceled {
		t.Fatalf("clean adapters: err = %v (%T), want exactly context.Canceled", err, err)
	}
	err := newNode(map[string]Invoker{"broken": brokenLifecycle{}}).Run(ctx)
	if err == context.Canceled || !errors.Is(err, context.Canceled) || !errors.Is(err, errBrokenAdapterClose) {
		t.Fatalf("failing adapter close: err = %v, want composite of Canceled and adapter close failure", err)
	}
}

type brokenLifecycle struct{}

var errBrokenAdapterClose = errors.New("adapter close failed")

func (brokenLifecycle) Invoke(string, []byte) ([]byte, error) { return nil, errors.New("unused") }
func (brokenLifecycle) Start() error                          { return nil }
func (brokenLifecycle) Close() error                          { return errBrokenAdapterClose }

// windowsJoinOwnedTask 构造生成器单层启动形状的 UTF-16LE 任务定义；测试宿主的
// config 是 POSIX 绝对路径，故这里仅将宿主路径代入 producer 形状供归属核验。
func windowsJoinOwnedTask(configPath string) []byte {
	escape := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	arguments := fmt.Sprintf(`--headless "C:\Program Files\aru\aru.exe" node run --config "%s" %s`,
		escape.Replace(configPath), TaskRunFlag)
	xml := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <Actions Context="Author">
    <Exec>
      <Command>C:\Windows\System32\conhost.exe</Command>
      <Arguments>%s</Arguments>
    </Exec>
  </Actions>
</Task>
`, escape.Replace(arguments))
	return encodeWindowsTaskText(xml)
}

type joinLockFake struct {
	holding      bool
	acquireCalls int
	failNth      int
	alwaysHeld   bool
	releaseErr   error
	events       []string
	onAcquire    func(*joinLockFake)
	onRelease    func(*joinLockFake)
}

func (l *joinLockFake) acquire(string, time.Time) (func() error, error) {
	l.acquireCalls++
	if l.alwaysHeld || (l.failNth != 0 && l.acquireCalls == l.failNth) {
		return nil, errNodeLockHeldForTest
	}
	l.holding = true
	l.events = append(l.events, "lock-acquire")
	if l.onAcquire != nil {
		l.onAcquire(l)
	}
	return func() error {
		if l.onRelease != nil {
			l.onRelease(l)
		}
		l.holding = false
		l.events = append(l.events, "lock-release")
		return l.releaseErr
	}, nil
}

func mustWindowsJoinTaskName(t *testing.T, configPath string) string {
	t.Helper()
	name, err := WindowsNodeTaskName(configPath)
	if err != nil {
		t.Fatal(err)
	}
	return name
}

func writeOldJoinMaterials(t *testing.T, dir string) (configPath, tokenPath string, configBytes []byte) {
	t.Helper()
	if err := WriteNodeConfig(dir, NodeConfigFile{
		Gateway: "https://old-gateway.test", GatewayPin: "sha256:" + strings.Repeat("b", 64), Device: "old-dev",
	}, "old-node-token"); err != nil {
		t.Fatal(err)
	}
	configPath = filepath.Join(dir, NodeConfigFilename)
	tokenPath = filepath.Join(dir, NodeTokenFilename)
	raw, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	return configPath, tokenPath, raw
}

func assertNoJoinHTTP(t *testing.T, hits *hitCounter) {
	t.Helper()
	if hits.count("/v1/pair/redeem") != 0 || hits.count("/v1/pair/collect") != 0 {
		t.Fatalf("http redeem=%d collect=%d, want 0/0", hits.count("/v1/pair/redeem"), hits.count("/v1/pair/collect"))
	}
}

func sawSchtasksVerb(runner *windowsXMLRunner, verb string) bool {
	for _, c := range runner.recorded() {
		if len(c) >= 2 && c[1] == verb {
			return true
		}
	}
	return false
}

// I4：默认 join 与 --no-service 的可预见本地拒绝必须在 redeem 前完成，HTTP 为零。
func TestJoinWindowsPreflightZeroHTTP(t *testing.T) {
	for _, tc := range []struct {
		name      string
		noService bool
		wantErr   string
		setup     func(*testing.T, string, *windowsXMLRunner, *joinLockFake)
	}{
		{
			name:    "legacy",
			wantErr: "legacy-node-install-detected",
			setup: func(_ *testing.T, _ string, runner *windowsXMLRunner, _ *joinLockFake) {
				runner.tasks = map[string][]byte{nodeServiceName: []byte("<Task></Task>")}
			},
		},
		{
			name:    "leaving",
			wantErr: "leftover token seal",
			setup: func(t *testing.T, dir string, _ *windowsXMLRunner, _ *joinLockFake) {
				if err := os.WriteFile(filepath.Join(dir, NodeTokenFilename)+NodeTokenLeavingSuffix, []byte("sealed"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:      "no-service derived task",
			noService: true,
			wantErr:   "leave first or omit --no-service",
			setup: func(t *testing.T, dir string, runner *windowsXMLRunner, _ *joinLockFake) {
				cfg := filepath.Join(dir, NodeConfigFilename)
				runner.tasks = map[string][]byte{mustWindowsJoinTaskName(t, cfg): windowsJoinOwnedTask(cfg)}
			},
		},
		{
			name:      "no-service lock held",
			noService: true,
			wantErr:   "node-admission-denied",
			setup: func(_ *testing.T, _ string, _ *windowsXMLRunner, lock *joinLockFake) {
				lock.alwaysHeld = true
			},
		},
		{
			name:    "default join lock held",
			wantErr: "node-admission-denied",
			setup: func(_ *testing.T, _ string, _ *windowsXMLRunner, lock *joinLockFake) {
				lock.alwaysHeld = true
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hits := newHitCounter()
			urlStr, pin := newApprovedJoinServer(t, hits)
			dir := t.TempDir()
			configPath, tokenPath, oldCfg := writeOldJoinMaterials(t, dir)
			runner := &windowsXMLRunner{}
			lock := &joinLockFake{}
			tc.setup(t, dir, runner, lock)
			_, err := Join(JoinOptions{
				Addrs: []string{urlStr}, Pin: pin, PairingID: "p_pre", Secret: "s_pre",
				DeviceName: "pre-dev", Offered: []string{"echo"}, DataDir: dir,
				Platform: "windows", PollInterval: time.Millisecond, PollDeadline: time.Second,
				NoService: tc.noService, Runner: runner, LockAcquire: lock.acquire,
				InstallService: func(ServiceInstallOptions) (*ServiceInstallResult, error) {
					t.Error("install must not run on preflight failure")
					return nil, errors.New("unreachable")
				},
			})
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want %s", err, tc.wantErr)
			}
			if strings.Contains(err.Error(), "join-pairing-consumed") {
				t.Fatalf("preflight wrapped as pairing-consumed: %v", err)
			}
			assertNoJoinHTTP(t, hits)
			if sawSchtasksVerb(runner, "/End") || sawSchtasksVerb(runner, "/Delete") {
				t.Fatalf("preflight issued stop/delete: %v", runner.recorded())
			}
			raw, readErr := os.ReadFile(configPath)
			if readErr != nil || string(raw) != string(oldCfg) {
				t.Fatalf("old config changed: read=%v", readErr)
			}
			if _, statErr := os.Stat(tokenPath); statErr != nil {
				t.Fatalf("old token lost: %v", statErr)
			}
		})
	}
}

// I6：持锁窗口覆盖旧 token/config 删除与新配置写入；install 必须在 release 之后。
func TestJoinWindowsLockWindowCoversRotation(t *testing.T) {
	hits := newHitCounter()
	urlStr, pin := newApprovedJoinServer(t, hits)
	dir := t.TempDir()
	configPath, tokenPath, oldCfg := writeOldJoinMaterials(t, dir)
	taskName := mustWindowsJoinTaskName(t, configPath)
	runner := &windowsXMLRunner{tasks: map[string][]byte{taskName: windowsJoinOwnedTask(configPath)}}
	lock := &joinLockFake{}
	lock.onAcquire = func(l *joinLockFake) {
		raw, readErr := os.ReadFile(configPath)
		if readErr != nil || string(raw) != string(oldCfg) {
			t.Errorf("acquire saw mutated config: read=%v", readErr)
		}
	}
	lock.onRelease = func(l *joinLockFake) {
		raw, readErr := os.ReadFile(tokenPath)
		if readErr != nil || strings.TrimSpace(string(raw)) != "tok-svc" {
			t.Errorf("release token = %q read=%v, want tok-svc while held", raw, readErr)
		}
		cfg, readErr := os.ReadFile(configPath)
		if readErr != nil || !strings.Contains(string(cfg), urlStr) {
			t.Errorf("release config missing new gateway: read=%v", readErr)
		}
		if !l.holding {
			t.Error("release ran after holding was cleared")
		}
	}
	installHeld := true
	res, err := Join(JoinOptions{
		Addrs: []string{urlStr}, Pin: pin, PairingID: "p_lockwin", Secret: "s_lockwin",
		DeviceName: "lock-dev", Offered: []string{"echo"}, DataDir: dir,
		Platform: "windows", PollInterval: time.Millisecond, PollDeadline: time.Second,
		Runner: runner, LockAcquire: lock.acquire,
		InstallService: func(ServiceInstallOptions) (*ServiceInstallResult, error) {
			installHeld = lock.holding
			raw, readErr := os.ReadFile(tokenPath)
			if readErr != nil || strings.TrimSpace(string(raw)) != "tok-svc" {
				t.Errorf("install token = %q read=%v", raw, readErr)
			}
			return &ServiceInstallResult{DefinitionPath: filepath.Join(dir, "task.xml"), Status: ServiceInstalled}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if hits.count("/v1/pair/redeem") != 1 || hits.count("/v1/pair/collect") != 1 {
		t.Fatalf("http redeem=%d collect=%d, want 1/1", hits.count("/v1/pair/redeem"), hits.count("/v1/pair/collect"))
	}
	if installHeld {
		t.Fatal("install ran while lock held")
	}
	if lock.acquireCalls != 1 {
		t.Fatalf("acquireCalls=%d, want 1 (owned task skips J1 probe)", lock.acquireCalls)
	}
	if !sawSchtasksVerb(runner, "/End") {
		t.Fatalf("missing /End: %v", runner.recorded())
	}
	newCfg, readErr := ReadNodeConfig(configPath)
	if readErr != nil || newCfg.Device != "dev-svc" || newCfg.Gateway != urlStr {
		t.Fatalf("new config = %+v read=%v", newCfg, readErr)
	}
	_ = res
}

func TestJoinWindowsNoServicePrintsManualCommandWithoutStopping(t *testing.T) {
	hits := newHitCounter()
	urlStr, pin := newApprovedJoinServer(t, hits)
	dir := t.TempDir()
	runner := &windowsXMLRunner{}
	lock := &joinLockFake{}
	installCalled := false
	var out strings.Builder
	_, err := Join(JoinOptions{
		Addrs: []string{urlStr}, Pin: pin, PairingID: "p_ns_win", Secret: "s_ns_win",
		DeviceName: "ns-dev", Offered: []string{"echo"}, DataDir: dir,
		Platform: "windows", PollInterval: time.Millisecond, PollDeadline: time.Second,
		Out: &out, NoService: true, Runner: runner, LockAcquire: lock.acquire,
		InstallService: func(ServiceInstallOptions) (*ServiceInstallResult, error) {
			installCalled = true
			return nil, errors.New("must not install")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if installCalled {
		t.Fatal("install called for --no-service")
	}
	if sawSchtasksVerb(runner, "/End") || sawSchtasksVerb(runner, "/Delete") {
		t.Fatalf("no-service stopped a task: %v", runner.recorded())
	}
	if lock.acquireCalls != 3 {
		t.Fatalf("acquireCalls=%d, want J1 probe + J3 probe + hold", lock.acquireCalls)
	}
	if lock.holding {
		t.Fatal("lock still held after join")
	}
	if !strings.Contains(out.String(), "aru node run --config "+filepath.Join(dir, NodeConfigFilename)) {
		t.Fatalf("missing manual command:\n%s", out.String())
	}
	if hits.count("/v1/pair/redeem") != 1 || hits.count("/v1/pair/collect") != 1 {
		t.Fatalf("http redeem=%d collect=%d, want 1/1", hits.count("/v1/pair/redeem"), hits.count("/v1/pair/collect"))
	}
}

func TestJoinWindowsStopFailureAfterCollectKeepsOldMaterials(t *testing.T) {
	hits := newHitCounter()
	urlStr, pin := newApprovedJoinServer(t, hits)
	dir := t.TempDir()
	configPath, tokenPath, oldCfg := writeOldJoinMaterials(t, dir)
	taskName := mustWindowsJoinTaskName(t, configPath)
	runner := &windowsXMLRunner{tasks: map[string][]byte{taskName: windowsJoinOwnedTask(configPath)}}
	lock := &joinLockFake{failNth: 1}
	_, err := Join(JoinOptions{
		Addrs: []string{urlStr}, Pin: pin, PairingID: "p_stopfail", Secret: "s_stopfail",
		DeviceName: "stop-dev", Offered: []string{"echo"}, DataDir: dir,
		Platform: "windows", PollInterval: time.Millisecond, PollDeadline: time.Second,
		Runner: runner, LockAcquire: lock.acquire,
		InstallService: func(ServiceInstallOptions) (*ServiceInstallResult, error) {
			t.Error("install must not run after stop-old failure")
			return nil, errors.New("unreachable")
		},
	})
	if err == nil || !strings.Contains(err.Error(), "join-pairing-consumed") || !strings.Contains(err.Error(), "node-still-running") {
		t.Fatalf("err = %v, want join-pairing-consumed node-still-running", err)
	}
	if hits.count("/v1/pair/redeem") != 1 || hits.count("/v1/pair/collect") != 1 {
		t.Fatalf("http redeem=%d collect=%d, want 1/1", hits.count("/v1/pair/redeem"), hits.count("/v1/pair/collect"))
	}
	raw, readErr := os.ReadFile(configPath)
	if readErr != nil || string(raw) != string(oldCfg) {
		t.Fatalf("old config damaged: read=%v", readErr)
	}
	if _, statErr := os.Stat(tokenPath); statErr != nil {
		t.Fatalf("old token lost: %v", statErr)
	}
}

func TestJoinWindowsJ3RejectsServiceAppearingDuringCollect(t *testing.T) {
	hits := newHitCounter()
	urlStr, pin := newApprovedJoinServer(t, hits)
	dir := t.TempDir()
	configPath := filepath.Join(dir, NodeConfigFilename)
	runner := &delayedTaskRunner{after: 2, addName: mustWindowsJoinTaskName(t, configPath), addDef: windowsJoinOwnedTask(configPath)}
	lock := &joinLockFake{}
	_, err := Join(JoinOptions{
		Addrs: []string{urlStr}, Pin: pin, PairingID: "p_j3", Secret: "s_j3",
		DeviceName: "j3-dev", Offered: []string{"echo"}, DataDir: dir,
		Platform: "windows", PollInterval: time.Millisecond, PollDeadline: time.Second,
		NoService: true, Runner: runner, LockAcquire: lock.acquire,
	})
	if err == nil || !strings.Contains(err.Error(), "join-pairing-consumed") || !strings.Contains(err.Error(), "leave first or omit --no-service") {
		t.Fatalf("err = %v, want pairing-consumed no-service conflict", err)
	}
	if hits.count("/v1/pair/redeem") != 1 || hits.count("/v1/pair/collect") != 1 {
		t.Fatalf("http redeem=%d collect=%d, want 1/1", hits.count("/v1/pair/redeem"), hits.count("/v1/pair/collect"))
	}
	if sawSchtasksVerb(&runner.windowsXMLRunner, "/End") {
		t.Fatalf("no-service /End after J3: %v", runner.recorded())
	}
}

func TestJoinWindowsDeletesCustomTokenFileWithEnvPathSet(t *testing.T) {
	hits := newHitCounter()
	urlStr, pin := newApprovedJoinServer(t, hits)
	dir := t.TempDir()
	customToken := filepath.Join(dir, "custom.token")
	if err := WriteNodeConfig(dir, NodeConfigFile{
		Gateway: "https://old-gateway.test", GatewayPin: "sha256:" + strings.Repeat("b", 64),
		Device: "old-dev", TokenFile: customToken,
	}, "old-custom-token"); err != nil {
		t.Fatal(err)
	}
	envPath := t.TempDir()
	lock := &joinLockFake{}
	_, err := Join(JoinOptions{
		Addrs: []string{urlStr}, Pin: pin, PairingID: "p_envtok", Secret: "s_envtok",
		DeviceName: "env-dev", Offered: []string{"echo"}, DataDir: dir,
		Platform: "windows", PollInterval: time.Millisecond, PollDeadline: time.Second,
		EnvPath: envPath, EnvPathSet: true, NoService: true,
		Runner: &windowsXMLRunner{}, LockAcquire: lock.acquire,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, statErr := os.Stat(customToken); !os.IsNotExist(statErr) {
		t.Fatalf("custom token still present: %v", statErr)
	}
	raw, readErr := os.ReadFile(filepath.Join(dir, NodeTokenFilename))
	if readErr != nil || strings.TrimSpace(string(raw)) != "tok-svc" {
		t.Fatalf("new token = %q read=%v", raw, readErr)
	}
	cfg, err := ReadNodeConfig(filepath.Join(dir, NodeConfigFilename))
	if err != nil || cfg.Path != envPath {
		t.Fatalf("cfg.Path = %q err=%v, want explicit %q", cfg.Path, err, envPath)
	}
}

func TestJoinWindowsReleaseErrorReturnsResultWithoutPairingConsumed(t *testing.T) {
	hits := newHitCounter()
	urlStr, pin := newApprovedJoinServer(t, hits)
	dir := t.TempDir()
	configPath, _, _ := writeOldJoinMaterials(t, dir)
	taskName := mustWindowsJoinTaskName(t, configPath)
	lock := &joinLockFake{releaseErr: errors.New("unlock failed")}
	installCalled := false
	res, err := Join(JoinOptions{
		Addrs: []string{urlStr}, Pin: pin, PairingID: "p_rel", Secret: "s_rel",
		DeviceName: "rel-dev", Offered: []string{"echo"}, DataDir: dir,
		Platform: "windows", PollInterval: time.Millisecond, PollDeadline: time.Second,
		Runner:      &windowsXMLRunner{tasks: map[string][]byte{taskName: windowsJoinOwnedTask(configPath)}},
		LockAcquire: lock.acquire,
		InstallService: func(ServiceInstallOptions) (*ServiceInstallResult, error) {
			installCalled = true
			return nil, errors.New("install after failed release")
		},
	})
	if err == nil || !strings.Contains(err.Error(), "node.lock release failed") || strings.Contains(err.Error(), "join-pairing-consumed") {
		t.Fatalf("err = %v, want release failure without pairing-consumed", err)
	}
	if res == nil || res.ConfigPath != configPath {
		t.Fatalf("result = %+v, want config already written", res)
	}
	if installCalled {
		t.Fatal("install ran after release failure")
	}
	cfg, readErr := ReadNodeConfig(configPath)
	if readErr != nil || cfg.Device != "dev-svc" {
		t.Fatalf("new config missing after release error: %+v read=%v", cfg, readErr)
	}
}

type delayedTaskRunner struct {
	windowsXMLRunner
	queries int
	after   int
	addName string
	addDef  []byte
}

func (r *delayedTaskRunner) Run(name string, args ...string) ([]byte, error) {
	out, err := r.windowsXMLRunner.Run(name, args...)
	if name == "schtasks" && len(args) > 0 && args[0] == "/Query" {
		r.queries++
		if r.queries == r.after && r.addName != "" {
			if r.tasks == nil {
				r.tasks = map[string][]byte{}
			}
			r.tasks[r.addName] = r.addDef
		}
	}
	return out, err
}
