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

// windowsJoinOwnedTask 构造动作 --config 指向任意路径的合法任务定义
// （UTF-16LE+BOM 与生成器同编码）：Windows 生成器校验盘符路径，测试宿主
// 的 config 不是盘符形状，手工构造供归属核验解析。
func windowsJoinOwnedTask(configPath string) []byte {
	escape := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	arguments := fmt.Sprintf(`--headless "C:\Windows\System32\conhost.exe" "C:\Program Files\aru\aru.exe" node run --config "%s" %s`,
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

// Windows 重 join 的停旧段（#303）：redeem 成功后、写新凭据前，本安装旧
// 节点必须已被 /End 并经锁等待证明退出，旧 node.token 随即删除——迟到实例
// 读不到令牌即被准入拒绝。改坏顺序（先写新凭据后停旧）或吞掉停旧错误，
// 本测试变红。
func TestJoinWindowsStopsExistingBeforeWritingCredentials(t *testing.T) {
	hits := newHitCounter()
	urlStr, pin := newApprovedJoinServer(t, hits)
	dir := t.TempDir()
	// 预置旧安装材料：node.json + node.token（旧凭据）。
	oldTokenPath := filepath.Join(dir, NodeTokenFilename)
	if err := WriteNodeConfig(dir, NodeConfigFile{
		Gateway: "https://old-gateway.test", GatewayPin: "sha256:" + strings.Repeat("b", 64), Device: "old-dev",
	}, "old-node-token"); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, NodeConfigFilename)
	taskName, err := WindowsNodeTaskName(configPath)
	if err != nil {
		t.Fatal(err)
	}
	runner := &windowsXMLRunner{}
	runner.tasks = map[string][]byte{
		taskName: windowsJoinOwnedTask(configPath),
	}
	lockCalls := 0
	installRan := false
	var out strings.Builder
	res, err := Join(JoinOptions{
		Addrs: []string{urlStr}, Pin: pin, PairingID: "p_stop", Secret: "s_stop",
		DeviceName: "stop-dev", Offered: []string{"echo"}, DataDir: dir,
		Platform: "windows", PollInterval: time.Millisecond, PollDeadline: time.Second,
		Out: &out, Runner: runner,
		WaitNodeLockRelease: func(dataDir string, deadline time.Time) error {
			lockCalls++
			// 停旧（/End + 锁等待）必须发生在 install 之前、写新凭据之前：
			// 此刻 node.json 还是旧内容。
			raw, readErr := os.ReadFile(configPath)
			if readErr != nil || !strings.Contains(string(raw), "old-gateway.test") {
				t.Errorf("stop-old ran after new config was written: read=%v", readErr)
			}
			return nil
		},
		InstallService: func(so ServiceInstallOptions) (*ServiceInstallResult, error) {
			installRan = true
			// 旧 token 文件已被删除并重建为新凭据：内容必须是 collect 下发的
			// 新 token，旧值不得残留。
			raw, readErr := os.ReadFile(oldTokenPath)
			if readErr != nil || strings.TrimSpace(string(raw)) != "tok-svc" {
				t.Errorf("node token at install time = %q (read %v), want fresh tok-svc", raw, readErr)
			}
			return &ServiceInstallResult{DefinitionPath: filepath.Join(dir, "task.xml"), Status: ServiceInstalled}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !installRan || lockCalls != 1 {
		t.Fatalf("installRan=%v lockCalls=%d", installRan, lockCalls)
	}
	sawEnd := false
	for _, c := range runner.recorded() {
		if c[1] == "/End" && c[3] == taskName {
			sawEnd = true
		}
	}
	if !sawEnd {
		t.Fatalf("derived task not /End-ed: %v", runner.recorded())
	}
	if raw, readErr := os.ReadFile(oldTokenPath); readErr != nil || strings.TrimSpace(string(raw)) != "tok-svc" {
		t.Fatalf("node token after join = %q (read %v), want fresh tok-svc", raw, readErr)
	}
	// 新凭据已写盘。
	newCfg, readErr := ReadNodeConfig(configPath)
	if readErr != nil || newCfg.Device != "dev-svc" || newCfg.Gateway != urlStr {
		t.Fatalf("new config = %+v read=%v", newCfg, readErr)
	}
	_ = res
}

// 停旧失败（锁等不到，例如同目录手工节点占用）→ join fail loud，旧
// node.json 与旧 node.token 原样保留；明确失败不双开（轴表）。吞错继续
// 写新凭据时本测试变红。
func TestJoinWindowsStopFailureKeepsOldMaterials(t *testing.T) {
	hits := newHitCounter()
	urlStr, pin := newApprovedJoinServer(t, hits)
	dir := t.TempDir()
	if err := WriteNodeConfig(dir, NodeConfigFile{
		Gateway: "https://old-gateway.test", GatewayPin: "sha256:" + strings.Repeat("b", 64), Device: "old-dev",
	}, "old-node-token"); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, NodeConfigFilename)
	_, err := Join(JoinOptions{
		Addrs: []string{urlStr}, Pin: pin, PairingID: "p_stopfail", Secret: "s_stopfail",
		DeviceName: "stop-dev", Offered: []string{"echo"}, DataDir: dir,
		Platform: "windows", PollInterval: time.Millisecond, PollDeadline: time.Second,
		Out: nil, Runner: &windowsXMLRunner{},
		WaitNodeLockRelease: func(dataDir string, deadline time.Time) error {
			return errors.New("node.lock held by another node process")
		},
		InstallService: func(ServiceInstallOptions) (*ServiceInstallResult, error) {
			t.Error("install must not run after stop-old failure")
			return nil, errors.New("unreachable")
		},
	})
	if err == nil || !strings.Contains(err.Error(), "node-still-running") {
		t.Fatalf("err = %v, want node-still-running", err)
	}
	raw, readErr := os.ReadFile(configPath)
	if readErr != nil || !strings.Contains(string(raw), "old-gateway.test") {
		t.Fatalf("old config damaged after failed join: read=%v", readErr)
	}
	if _, statErr := os.Stat(filepath.Join(dir, NodeTokenFilename)); statErr != nil {
		t.Fatalf("old token lost after failed join: %v", statErr)
	}
}
