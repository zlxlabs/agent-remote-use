package client

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestLeaseAcquireDesktopAndBrowserShorthand(t *testing.T) {
	var got map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/leases" {
			t.Errorf("request=%s %s", r.Method, r.URL.Path)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"lease_id":"l_1","resources":[]}`))
	}))
	defer server.Close()

	op := mustOp(t, "lease.acquire")
	err := op.Run(&Env{Gateway: server.URL, Token: "t", Stdout: io.Discard}, map[string]string{
		"device":  "mac1",
		"holder":  "t",
		"desktop": "1",
		"browser": "webbridge:work,ego:work#2",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []any{lease.ResourceDesktop, "browser:webbridge:work", "browser:ego:work#2"}
	if !reflect.DeepEqual(got["resources"], want) || got["device"] != "mac1" {
		t.Fatalf("payload=%v want resources=%v", got, want)
	}
}

// clear-quarantine-cli-posts-handle：`aru lease clear-quarantine` 把句柄原样
// 放进请求体的 lease 字段发到 /v1/leases/clear-quarantine（跨发布边界：
// 服务端按请求体的 lease 键取句柄）。改坏 op 的路径或字段名本测试红。
func TestLeaseClearQuarantinePostsHandle(t *testing.T) {
	var gotPath string
	var gotBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(body, &gotBody); err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write([]byte(`{"cleared":[],"pending":[{"device":"mac1","resources":["desktop:agent-desktop"]}],"skipped":[]}`))
	}))
	defer server.Close()

	op := mustOp(t, "lease.clear_quarantine")
	if err := op.Run(&Env{Gateway: server.URL, Token: "t", Stdout: io.Discard}, map[string]string{
		"lease": "l_1.abcdef",
	}); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/v1/leases/clear-quarantine" || gotBody["lease"] != "l_1.abcdef" {
		t.Fatalf("POST %s body=%v want /v1/leases/clear-quarantine lease=l_1.abcdef", gotPath, gotBody)
	}
}

// clear-quarantine-not-exposed-to-mcp：操作表里有 lease.clear_quarantine，
// 但 MCP 工具列表不得含它（#236：自解除入口只给持句柄的 CLI 会话）。
// 把操作加进 MCP 白名单或改 mcpToolName 暴露它，本测试红。
func TestClearQuarantineNotExposedToMCP(t *testing.T) {
	mustOp(t, "lease.clear_quarantine")
	for _, tool := range mcpTools() {
		if tool.Name == "lease_clear_quarantine" {
			t.Fatal("MCP tools list exposes lease_clear_quarantine")
		}
	}
	if isMCPAgentTool("lease_clear_quarantine") {
		t.Fatal("lease_clear_quarantine is in the MCP agent tool whitelist")
	}
}

func TestLeaseAcquireBrowserShorthandRequiresBackend(t *testing.T) {
	op := mustOp(t, "lease.acquire")
	for _, browser := range []string{"work", "webbridge", "browser:work", ""} {
		if browser == "" {
			continue
		}
		err := op.Run(&Env{Gateway: "http://127.0.0.1:1", Token: "t", Stdout: io.Discard}, map[string]string{
			"device":  "mac1",
			"holder":  "t",
			"browser": browser,
		})
		if err == nil || !proto.Is(err, proto.BAD_REQUEST) || !strings.Contains(err.Error(), "backend") {
			t.Fatalf("browser=%q err=%v want BAD_REQUEST naming backend", browser, err)
		}
	}
}

// acquire-sends-client-handle（跨发布边界，#494）：op 实际发出的 POST
// /v1/leases payload 必须带前置生成的 lease_id 与 holder_key_hash（secret
// 的 SHA-256 hex），且不含明文 secret；响应不含 lease 字段时客户端本地把
// 前置句柄填进对外 JSON；--handle-file 在发请求前原子落盘 0600。改坏任
// 一环节本测试红。
func TestLeaseAcquireSendsClientGeneratedHandle(t *testing.T) {
	var mu sync.Mutex
	var gotBody []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotBody = b
		mu.Unlock()
		// 网关响应不含 lease 句柄（#494）。
		_, _ = w.Write([]byte(`{"lease_id":"x","resources":["desktop:agent-desktop"]}`))
	}))
	defer server.Close()

	handleFile := filepath.Join(t.TempDir(), "lease.handle")
	stdout := &bytes.Buffer{}
	op := mustOp(t, "lease.acquire")
	if err := op.Run(&Env{Gateway: server.URL, Token: "t", Stdout: stdout, Stderr: io.Discard}, map[string]string{
		"device": "mac1", "holder": "t", "desktop": "1", "handle-file": handleFile,
	}); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	body := append([]byte(nil), gotBody...)
	mu.Unlock()
	var req map[string]any
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("payload not JSON: %s (%v)", body, err)
	}
	id, _ := req["lease_id"].(string)
	hash, _ := req["holder_key_hash"].(string)
	if !proto.ValidLeaseID(id) {
		t.Fatalf("payload lease_id=%q must be a client-generated l_ id", id)
	}
	if !proto.ValidSecretHash(hash) {
		t.Fatalf("payload holder_key_hash=%q must be 64 lowercase hex", hash)
	}

	var out map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("stdout not JSON: %s", stdout.String())
	}
	handle, _ := out["lease"].(string)
	if handle == "" || !strings.HasPrefix(handle, id+".") {
		t.Fatalf("stdout lease=%q want local handle prefixed by payload lease_id %q", handle, id)
	}
	secret := strings.TrimPrefix(handle, id+".")
	if bytes.Contains(body, []byte(secret)) {
		t.Fatalf("payload must not carry the plain secret: %s", body)
	}
	secretBytes, err := os.ReadFile(handleFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(secretBytes) != handle {
		t.Fatalf("handle file=%q want %q", secretBytes, handle)
	}
	fi, err := os.Stat(handleFile)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("handle file mode=%v want 0600", fi.Mode().Perm())
	}
}

// acquire-failure-emits-handle-hint（#494）：请求已发出后的失败路径必须向
// stderr 输出一行句柄恢复指引（含 handle 与 aru lease get/release 指引）；
// 本地参数校验失败（请求未发出）不写文件也不输出句柄。
func TestLeaseAcquireErrorEmitsHandleHint(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"code":"BUSY","message":"busy"}`))
	}))
	defer server.Close()

	stderr := &bytes.Buffer{}
	stdout := &bytes.Buffer{}
	op := mustOp(t, "lease.acquire")
	err := op.Run(&Env{Gateway: server.URL, Token: "t", Stdout: stdout, Stderr: stderr}, map[string]string{
		"device": "mac1", "holder": "t", "desktop": "1",
	})
	if err == nil {
		t.Fatal("acquire must fail")
	}
	hint := stderr.String()
	if !strings.Contains(hint, "lease handle ") || !strings.Contains(hint, "aru lease get") || !strings.Contains(hint, "aru lease release") {
		t.Fatalf("stderr must carry the handle recovery hint, got %q", hint)
	}
	handle := hint[len("lease handle "):]
	if i := strings.Index(handle, " "); i >= 0 {
		handle = handle[:i]
	}
	if !strings.Contains(handle, ".") {
		t.Fatalf("hint must carry the generated handle, got %q", hint)
	}
	if stdout.Len() != 0 {
		t.Fatalf("failed acquire must not print a result, got %s", stdout.String())
	}

	// 本地参数校验失败（请求未发出）：不输出句柄。
	stderr.Reset()
	if err := op.Run(&Env{Gateway: server.URL, Token: "t", Stdout: io.Discard, Stderr: stderr}, map[string]string{
		"holder": "t",
	}); err == nil {
		t.Fatal("missing selector must fail locally")
	}
	if strings.Contains(stderr.String(), "lease handle ") {
		t.Fatalf("local validation failure must not emit the handle, got %q", stderr.String())
	}
}
