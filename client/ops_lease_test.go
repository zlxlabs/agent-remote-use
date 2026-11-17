package client

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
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
