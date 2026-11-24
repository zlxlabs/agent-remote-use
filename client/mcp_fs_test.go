package client

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// fsMCPEnv 构造直连假网关的 MCP 环境。
func fsMCPEnv(gwURL string) *Env {
	return &Env{Gateway: gwURL, Token: "agent", Stderr: io.Discard}
}

// MCP fs_pull 预算内完成：pull 调用 + 下载落盘到保留原文件名（含扩展名）
// 的临时子目录，返回路径与元信息。改坏编排、文件名保留或元信息投影会红。
func TestMCPFsPullSavesOriginalNameWithinBudget(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	payload := []byte("mcp-pull-bytes")
	g := newFsTestGateway(t, fsPullStep(t, payload, "trace.log"))
	g.filePayload = payload

	result, rpcErr := callTool(fsMCPEnv(g.srv.URL), json.RawMessage(
		`{"name":"fs_pull","arguments":{"path":"/srv/trace.log","lease":"L.1","max_bytes":100}}`,
	), &mcpLeaseMemory{})
	if rpcErr != nil || result.IsError || len(result.Content) != 1 {
		t.Fatalf("rpc=%v result=%+v", rpcErr, result)
	}
	var out struct {
		FileID        string `json:"file_id"`
		Name          string `json:"name"`
		Size          int64  `json:"size"`
		SHA256        string `json:"sha256"`
		SourceChanged bool   `json:"source_changed"`
		Path          string `json:"path"`
	}
	if err := json.Unmarshal([]byte(result.Content[0].Text), &out); err != nil {
		t.Fatal(err, result.Content[0].Text)
	}
	if out.FileID != "f_art1" || out.Name != "trace.log" || out.Size != int64(len(payload)) || out.SourceChanged {
		t.Fatalf("meta=%+v text=%s", out, result.Content[0].Text)
	}
	if filepath.Base(out.Path) != "trace.log" || !strings.HasPrefix(filepath.Base(filepath.Dir(out.Path)), "aru-fs-pull-") {
		t.Fatalf("path must keep the original name in a temp subdir: %q", out.Path)
	}
	got, err := os.ReadFile(out.Path)
	if err != nil || string(got) != string(payload) {
		t.Fatalf("saved bytes err=%v got=%q", err, got)
	}
	res, tool, params := lastCallResourceTool(t, g.calls())
	if res != "fs" || tool != "pull" || params["path"] != "/srv/trace.log" {
		t.Fatalf("call=%s/%s params=%v", res, tool, params)
	}
	if params["max_bytes"] != float64(100) {
		t.Fatalf("max_bytes must be forwarded: %v", params)
	}
}

// MCP fs_pull 调用在途且预算耗尽：返回 RUNNING note 携带 call_id 供
// call_result 续查；MCP_BUDGET_RUNNING 标记可 grep。调用已发出，至多一次，
// 绝不重发。改坏预算边界或重发调用会红。
func TestMCPFsPullRunningNoteWhenOverBudget(t *testing.T) {
	g := newFsTestGateway(t, "")
	g.callStatus = proto.CallRunning
	env := fsMCPEnv(g.srv.URL)
	result, rpcErr := callToolWithClock(env, json.RawMessage(
		`{"name":"fs_pull","arguments":{"path":"/srv/trace.log","lease":"L.1"}}`,
	), &mcpLeaseMemory{}, 150*time.Millisecond, time.Now)
	if rpcErr != nil || result.IsError {
		t.Fatalf("rpc=%v result=%+v", rpcErr, result)
	}
	if !strings.Contains(result.Content[0].Text, "MCP_BUDGET_RUNNING") || !strings.Contains(result.Content[0].Text, "call_id") {
		t.Fatalf("running note missing: %s", result.Content[0].Text)
	}
	if len(g.calls()) != 1 {
		t.Fatalf("exactly one dispatch allowed, got %d", len(g.calls()))
	}
}

// MCP fs_pull 的调用请求未确认送达（预算在 POST 前已耗尽）：按 RESULT_UNKNOWN
// 语义返回（不重发，Agent 用 call_id 查询），不冒充 RUNNING。改坏分支会红。
func TestMCPFsPullUnconfirmedDispatchReportsUnknown(t *testing.T) {
	g := newFsTestGateway(t, "")
	env := fsMCPEnv(g.srv.URL)
	result, rpcErr := callToolWithClock(env, json.RawMessage(
		`{"name":"fs_pull","arguments":{"path":"/srv/trace.log","lease":"L.1"}}`,
	), &mcpLeaseMemory{}, time.Nanosecond, time.Now)
	if rpcErr != nil || result.IsError {
		t.Fatalf("rpc=%v result=%+v", rpcErr, result)
	}
	if !strings.Contains(result.Content[0].Text, string(proto.RESULT_UNKNOWN)) || strings.Contains(result.Content[0].Text, "MCP_BUDGET_RUNNING") {
		t.Fatalf("want RESULT_UNKNOWN note, got %s", result.Content[0].Text)
	}
	if len(g.calls()) != 0 {
		t.Fatalf("expired budget must not dispatch, got %d", len(g.calls()))
	}
}

// MCP fs_push 预算内完成两步：上传 + push 调用，输出 {file_id, path, size,
// sha256, version}。改坏编排或输出形状会红。
func TestMCPFsPushWithinBudget(t *testing.T) {
	src := filepath.Join(t.TempDir(), "report.txt")
	if err := os.WriteFile(src, []byte("mcp-push-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	g := newFsTestGateway(t, `{"path":"/srv/report.txt","size":14,"sha256":"abc","version":"sha256:v2"}`)
	result, rpcErr := callTool(fsMCPEnv(g.srv.URL), json.RawMessage(
		`{"name":"fs_push","arguments":{"path":"`+src+`","dest":"/srv/report.txt","lease":"L.1","if_exists":"replace","expected_version":"sha256:v1"}}`,
	), &mcpLeaseMemory{})
	if rpcErr != nil || result.IsError {
		t.Fatalf("rpc=%v result=%+v", rpcErr, result)
	}
	var out struct {
		FileID  string `json:"file_id"`
		Path    string `json:"path"`
		Size    int64  `json:"size"`
		SHA256  string `json:"sha256"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal([]byte(result.Content[0].Text), &out); err != nil {
		t.Fatal(err, result.Content[0].Text)
	}
	if out.FileID != "f_up1" || out.Path != "/srv/report.txt" || out.Version != "sha256:v2" {
		t.Fatalf("out=%s", result.Content[0].Text)
	}
	res, tool, params := lastCallResourceTool(t, g.calls())
	if res != "fs" || tool != "push" {
		t.Fatalf("call=%s/%s", res, tool)
	}
	if params["source"] != "aru-file:f_up1" || params["expected_version"] != "sha256:v1" {
		t.Fatalf("params=%v", params)
	}
}

// MCP fs_push 上传阶段超预算：调用尚未发出，直接报 MCP_TIMEOUT（区别于
// 调用阶段的 RUNNING——那个已发出去、不能重发）。改坏两阶段预算语义会红。
func TestMCPFsPushUploadTimeoutReportsTimeout(t *testing.T) {
	g := newFsTestGateway(t, "")
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Go 只在 body 读完后启动断连检测（backgroundRead）；先排干 body，
		// 客户端预算超时断开后 r.Context() 才会取消，本 handler 才能返回。
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	defer hang.Close()
	src := filepath.Join(t.TempDir(), "hang.txt")
	if err := os.WriteFile(src, []byte("hang"), 0o600); err != nil {
		t.Fatal(err)
	}

	env := fsMCPEnv(hang.URL)
	result, rpcErr := callToolWithClock(env, json.RawMessage(
		`{"name":"fs_push","arguments":{"path":"`+src+`","dest":"/srv/x","lease":"L.1"}}`,
	), &mcpLeaseMemory{}, 50*time.Millisecond, time.Now)
	if rpcErr != nil {
		t.Fatalf("rpc=%v", rpcErr)
	}
	if !strings.Contains(result.Content[0].Text, "MCP_TIMEOUT") {
		t.Fatalf("want MCP_TIMEOUT, got %s", result.Content[0].Text)
	}
	if len(g.calls()) != 0 {
		t.Fatalf("push call must not be issued after upload timeout: %d", len(g.calls()))
	}
}
