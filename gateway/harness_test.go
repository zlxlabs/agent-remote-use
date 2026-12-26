package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

var (
	gatewayTemplateOnce sync.Once
	gatewayTemplateMu   sync.Mutex
	gatewayTemplateDir  string
	gatewayTemplateErr  error
)

func cloneGatewayTemplate(t *testing.T, dst string) string {
	t.Helper()
	gatewayTemplateOnce.Do(func() {
		dir, err := os.MkdirTemp("", "aru-gw-template-*")
		if err != nil {
			gatewayTemplateErr = err
			return
		}
		if _, err := Init(dir); err != nil {
			_ = os.RemoveAll(dir)
			gatewayTemplateErr = err
			return
		}
		gatewayTemplateMu.Lock()
		gatewayTemplateDir = dir
		gatewayTemplateMu.Unlock()
	})
	if gatewayTemplateErr != nil {
		t.Fatal(gatewayTemplateErr)
	}
	gatewayTemplateMu.Lock()
	tmplDir := gatewayTemplateDir
	gatewayTemplateMu.Unlock()
	var admin string
	for _, name := range []string{"aru.db", "aru.db-wal", "aru.db-shm", "admin.token"} {
		raw, err := os.ReadFile(filepath.Join(tmplDir, name))
		if err != nil {
			if os.IsNotExist(err) && (name == "aru.db-wal" || name == "aru.db-shm") {
				continue
			}
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dst, name), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if name == "admin.token" {
			admin = strings.TrimSpace(string(raw))
		}
	}
	if admin == "" {
		t.Fatal("gateway template admin.token is empty")
	}
	return admin
}

func cleanupGatewayTemplate() {
	gatewayTemplateMu.Lock()
	dir := gatewayTemplateDir
	gatewayTemplateDir = ""
	gatewayTemplateMu.Unlock()
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
}

func newTestHTTPClient(t *testing.T) *http.Client {
	t.Helper()
	tr := &http.Transport{}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr}
}

func shutdownHarness(g *Gateway, srv *http.Server) error {
	// 先断开全部节点会话，等 readLoop 退出链（dropConn→markOffline 写库）
	// 收敛后再关 HTTP 与库：本 cleanup 在各假节点连接的 cleanup 之前执行，若先关
	// 库，退出链的写库会撞上已关闭的连接池，与 TempDir 清理竞态残留
	// WAL 文件（count=30 下复现 directory not empty）。
	g.mu.Lock()
	sessions := make([]*wsSession, 0, len(g.conns))
	for _, s := range g.conns {
		sessions = append(sessions, s)
	}
	g.mu.Unlock()
	for _, s := range sessions {
		if s.conn != nil {
			s.close("test done")
		}
	}
	for i := 0; i < 500; i++ {
		g.mu.Lock()
		empty := len(g.conns) == 0
		g.mu.Unlock()
		if empty {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if srv != nil {
		_ = srv.Close()
	}
	return g.Close()
}

type harness struct {
	g      *Gateway
	url    string
	admin  string
	srv    *http.Server
	dir    string
	client *http.Client
}

func startGateway(t *testing.T) *harness {
	t.Helper()
	dir := t.TempDir()
	admin := cloneGatewayTemplate(t, dir)
	g, err := Open(dir, lease.SystemClock{})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: g.Handler()}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = shutdownHarness(g, srv)
	})
	client := newTestHTTPClient(t)
	return &harness{g: g, url: "http://" + ln.Addr().String(), admin: admin, srv: srv, dir: dir, client: client}
}

func (h *harness) do(t *testing.T, token, method, path string, in any, wantStatus int) []byte {
	t.Helper()
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, h.url+path, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := h.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != wantStatus {
		t.Fatalf("%s %s status=%d want=%d body=%s", method, path, resp.StatusCode, wantStatus, raw)
	}
	return raw
}

func (h *harness) createAgent(t *testing.T, resources ...string) string {
	t.Helper()
	raw := h.do(t, h.admin, "POST", "/v1/admin/tokens", map[string]string{
		"kind": proto.KindAgent, "user": "u1", "resources": strings.Join(resources, ","),
	}, http.StatusOK)
	var out struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out.Token
}

func (h *harness) bindResourceAdapter(t *testing.T, device, resource, adapter string) {
	t.Helper()
	h.g.mu.Lock()
	defer h.g.mu.Unlock()
	if h.g.resourceAdapters == nil {
		h.g.resourceAdapters = make(map[string]map[string]string)
	}
	if h.g.resourceAdapters[device] == nil {
		h.g.resourceAdapters[device] = make(map[string]string)
	}
	h.g.resourceAdapters[device][resource] = adapter
}

// declareResources 按真实 hello 形状登记设备资源声明（resource -> adapter
// 名组合取自 declRegistry 的注册声明，过 validateResourceAdapters 校验），
// 供只测授予逻辑、不起真实节点连接的测试使用。
func (h *harness) declareResources(t *testing.T, device string, resources ...string) {
	t.Helper()
	declared := make(map[string]string, len(resources))
	for _, r := range resources {
		switch {
		case r == lease.ResourceDesktop:
			declared[r] = "desktop"
		case r == "desktop:cua":
			declared[r] = "cua"
		case r == "exec":
			declared[r] = "exec"
		case r == "echo":
			declared[r] = "echo"
		case strings.HasPrefix(r, "browser:ego:"):
			declared[r] = "ego"
		case strings.HasPrefix(r, "browser:webbridge:"):
			declared[r] = "webbridge"
		default:
			t.Fatalf("declareResources: no declared adapter for resource %q", r)
		}
	}
	h.g.mu.Lock()
	defer h.g.mu.Unlock()
	if err := h.g.validateResourceAdapters(declared); err != nil {
		t.Fatalf("declareResources %v: %v", resources, err)
	}
	if h.g.resourceAdapters[device] == nil {
		h.g.resourceAdapters[device] = make(map[string]string)
	}
	for r, a := range declared {
		h.g.resourceAdapters[device][r] = a
	}
}

// nopInvoker 只用于占住声明位（desktop 仅做互斥锁，永不被调用），
// 供 testInvokersWithDeclarations 包上真实声明形状。
type nopInvoker struct{}

func (nopInvoker) Invoke(string, []byte) ([]byte, error) { return nil, nil }

func (h *harness) addDevice(t *testing.T, name string) string {
	t.Helper()
	raw := h.do(t, h.admin, "POST", "/v1/admin/devices", map[string]string{"name": name}, http.StatusOK)
	var out struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out.Token
}

func waitStatus(t *testing.T, h *harness, token, name, status string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		raw := h.do(t, token, "GET", "/v1/status", nil, http.StatusOK)
		var out struct {
			Devices []struct {
				Name   string `json:"name"`
				Status string `json:"status"`
			} `json:"devices"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		for _, d := range out.Devices {
			if d.Name == name && d.Status == status {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("device %s never reached %s", name, status)
}
