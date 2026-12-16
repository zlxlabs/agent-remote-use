package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// fsTestGateway 模拟网关的调用与文件端点：记录 call body（跨边界断言实际
// 下发的 resource/tool/params），返回可控的调用结果与文件字节。
type fsTestGateway struct {
	mu sync.Mutex

	callBodies []map[string]any
	callResult string // SUCCEEDED 时的 result JSON 原文
	callError  string // 非空时 status=FAILED 并带该 error 文本
	callStatus string // 覆盖 status（空取 SUCCEEDED/FAILED）
	hangCalls  bool   // true 时 calls 端点收到请求后挂起不响应（模拟响应未确认送达）

	filePayload []byte
	fileName    string
	uploadBody  []byte
	uploadName  string
	uploadFails bool

	srv *httptest.Server
}

func newFsTestGateway(t *testing.T, result string) *fsTestGateway {
	t.Helper()
	g := &fsTestGateway{callResult: result}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/calls", g.serveCall)
	mux.HandleFunc("GET /v1/files/", g.serveFile)
	mux.HandleFunc("POST /v1/files", g.serveUpload)
	g.srv = httptest.NewServer(mux)
	t.Cleanup(g.srv.Close)
	return g
}

func (g *fsTestGateway) serveCall(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var m map[string]any
	_ = json.Unmarshal(body, &m)
	g.mu.Lock()
	g.callBodies = append(g.callBodies, m)
	hang, status, callErr, result := g.hangCalls, g.callStatus, g.callError, g.callResult
	g.mu.Unlock()
	if hang {
		// 先排干 body：Go 只在 body 读完后启动断连检测（backgroundRead），
		// 客户端预算超时断开后本 handler 才能随 r.Context() 取消返回。
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
		return
	}
	if status == "" {
		status = proto.CallSucceeded
		if callErr != "" {
			status = proto.CallFailed
		}
	}
	if result == "" {
		result = "null"
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"call_id": m["call_id"], "status": status, "error": callErr, "result": json.RawMessage(result),
	})
}

func (g *fsTestGateway) serveFile(w http.ResponseWriter, _ *http.Request) {
	g.mu.Lock()
	payload := g.filePayload
	g.mu.Unlock()
	sum := sha256.Sum256(payload)
	w.Header().Set("X-ARU-SHA256", hex.EncodeToString(sum[:]))
	w.Header().Set("X-ARU-Size", strconv.Itoa(len(payload)))
	_, _ = w.Write(payload)
}

func (g *fsTestGateway) serveUpload(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	g.mu.Lock()
	g.uploadBody = body
	g.uploadName = r.URL.Query().Get("name")
	fail := g.uploadFails
	g.mu.Unlock()
	if fail {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"STORAGE_FULL","message":"storage limit exceeded"}`))
		return
	}
	sum := sha256.Sum256(body)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"file_id": "f_up1", "name": g.uploadName, "sha256": hex.EncodeToString(sum[:]), "size": len(body),
	})
}

func (g *fsTestGateway) calls() []map[string]any {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]map[string]any(nil), g.callBodies...)
}

func lastCallResourceTool(t *testing.T, calls []map[string]any) (string, string, map[string]any) {
	t.Helper()
	if len(calls) == 0 {
		t.Fatal("no call issued")
	}
	last := calls[len(calls)-1]
	params, _ := last["params"].(map[string]any)
	res, _ := last["resource"].(string)
	tool, _ := last["tool"].(string)
	return res, tool, params
}

// fsPullStep sha256 写进 pull result，供网关假响应构造。
func fsPullStep(t *testing.T, payload []byte, name string) string {
	t.Helper()
	sum := sha256.Sum256(payload)
	result, err := json.Marshal(map[string]any{
		"file": "f_art1", "name": name, "size": len(payload),
		"sha256": hex.EncodeToString(sum[:]), "source_changed": false,
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(result)
}

// aru fs pull 两步编排：先 device_call(pull) 拿 file_id，再下载落盘并做
// 双重哈希校验；输出含 file_id/name/size/sha256/source_changed/out。
// 改坏编排顺序、校验或输出形状会红。
func TestFsPullOpTwoStepOrchestration(t *testing.T) {
	payload := []byte{0, 1, 2, 0xff, 0x7f, 'A', 0} // 非 UTF-8 字节
	g := newFsTestGateway(t, fsPullStep(t, payload, "data.bin"))
	g.filePayload = payload

	op := mustOp(t, "fs.pull")
	out := filepath.Join(t.TempDir(), "out.bin")
	env := &Env{Gateway: g.srv.URL, Token: "agent", Stdout: io.Discard}
	if err := op.Run(env, map[string]string{"path": "/srv/data.bin", "out": out, "lease": "L.1", "max_bytes": ""}); err != nil {
		t.Fatalf("fs pull: %v", err)
	}
	res, tool, params := lastCallResourceTool(t, g.calls())
	if res != "fs" || tool != "pull" {
		t.Fatalf("resource/tool=%s/%s", res, tool)
	}
	if params["path"] != "/srv/data.bin" {
		t.Fatalf("pull params=%v", params)
	}
	got, err := os.ReadFile(out)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("downloaded bytes err=%v got=%v", err, got)
	}
}

// fs pull 响应缺 file_id（节点未返回产物 ID）时明确报错且不 panic：
// 错误检查与空值检查拆分后，err==nil 时绝不再调 err.Error()（finding 2）。
// 改坏拆分或回退到合并判断会红。
func TestFsPullMissingFileIDErrorsWithoutPanic(t *testing.T) {
	g := newFsTestGateway(t, `{"name":"data.bin","size":3,"sha256":"abc","source_changed":false}`)
	op := mustOp(t, "fs.pull")
	err := op.Run(&Env{Gateway: g.srv.URL, Token: "a", Stdout: io.Discard},
		map[string]string{"path": "/srv/x", "out": filepath.Join(t.TempDir(), "o.bin"), "lease": "L.1"})
	if err == nil || !strings.Contains(err.Error(), "missing file id") {
		t.Fatalf("err=%v want missing file id", err)
	}
	if len(g.calls()) != 1 {
		t.Fatalf("exactly one call expected, got %d", len(g.calls()))
	}
}

// fs pull 响应缺 sha256 时拒绝：没有声明哈希就不落盘（finding 3），
// fsDownloadTo 兑底同样的拒绝。改坏空哈希静默跳过校验会红。
func TestFsPullEmptyResultHashRejected(t *testing.T) {
	g := newFsTestGateway(t, `{"file":"f_art1","name":"data.bin","size":3,"source_changed":false}`)
	g.filePayload = []byte("abc")
	op := mustOp(t, "fs.pull")
	err := op.Run(&Env{Gateway: g.srv.URL, Token: "a", Stdout: io.Discard},
		map[string]string{"path": "/srv/x", "out": filepath.Join(t.TempDir(), "o.bin"), "lease": "L.1"})
	if err == nil || !strings.Contains(err.Error(), "missing sha256") {
		t.Fatalf("err=%v want missing sha256", err)
	}

	// 兑底：直接调 fsDownloadTo 传空 wantSHA 也必须拒绝。
	c := &Client{Gateway: g.srv.URL, Token: "a"}
	_, derr := fsDownloadTo(context.Background(), c, "L.1", "f_art1", "", filepath.Join(t.TempDir(), "d.bin"))
	if derr == nil || !proto.Is(derr, proto.FILE_HASH_MISMATCH) {
		t.Fatalf("fsDownloadTo empty wantSHA err=%v want FILE_HASH_MISMATCH", derr)
	}
}

// fs pull 下载字节与 pull 结果声明不符时 FILE_HASH_MISMATCH，且不落盘、
// 清理临时文件。改坏双重校验或原子落盘会红。
func TestFsPullHashMismatchLeavesNoOutput(t *testing.T) {
	payload := []byte("declared-bytes")
	g := newFsTestGateway(t, fsPullStep(t, payload, "data.bin"))
	g.filePayload = []byte("tampered!!!!!!!")

	op := mustOp(t, "fs.pull")
	dir := t.TempDir()
	out := filepath.Join(dir, "out.bin")
	err := op.Run(&Env{Gateway: g.srv.URL, Token: "a", Stdout: io.Discard},
		map[string]string{"path": "/srv/data.bin", "out": out, "lease": "L.1"})
	if err == nil || !proto.Is(err, proto.FILE_HASH_MISMATCH) {
		t.Fatalf("err=%v want FILE_HASH_MISMATCH", err)
	}
	if _, e := os.Stat(out); !os.IsNotExist(e) {
		t.Fatal("failed pull must not create --out")
	}
	entries, e := os.ReadDir(dir)
	if e != nil || len(entries) != 0 {
		t.Fatalf("temp leftovers: %v %v", e, entries)
	}
}

// aru fs push 两步编排：先上传本地文件拿 file_id，再 device_call(push) 且
// source 是 aru-file 引用、if_exists/expected_version 原样透传；输出投影
// {file_id, path, size, sha256, version}。改坏编排或参数透传会红。
func TestFsPushOpTwoStepOrchestration(t *testing.T) {
	payload := []byte("local-payload-42")
	result := `{"path":"/srv/dest.bin","size":16,"sha256":"abc","version":"sha256:def"}`
	g := newFsTestGateway(t, result)

	op := mustOp(t, "fs.push")
	src := filepath.Join(t.TempDir(), "payload.txt")
	if err := os.WriteFile(src, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	env := &Env{Gateway: g.srv.URL, Token: "agent", Stdout: &buf}
	if err := op.Run(env, map[string]string{
		"path": src, "dest": "/srv/dest.bin", "lease": "L.1",
		"if_exists": "replace", "expected_version": "sha256:prev",
	}); err != nil {
		t.Fatalf("fs push: %v", err)
	}
	if g.uploadName != "payload.txt" || !bytes.Equal(g.uploadBody, payload) {
		t.Fatalf("upload name=%q body=%q", g.uploadName, g.uploadBody)
	}
	res, tool, params := lastCallResourceTool(t, g.calls())
	if res != "fs" || tool != "push" {
		t.Fatalf("resource/tool=%s/%s", res, tool)
	}
	if params["source"] != "aru-file:f_up1" || params["path"] != "/srv/dest.bin" ||
		params["if_exists"] != "replace" || params["expected_version"] != "sha256:prev" {
		t.Fatalf("push params=%v", params)
	}
	var printed map[string]any
	if err := json.Unmarshal(buf.Bytes(), &printed); err != nil {
		t.Fatal(err, buf.String())
	}
	for _, key := range []string{"file_id", "path", "size", "sha256", "version"} {
		if printed[key] == nil {
			t.Fatalf("push output missing %s: %s", key, buf.String())
		}
	}
	if printed["file_id"] != "f_up1" || printed["path"] != "/srv/dest.bin" {
		t.Fatalf("push output=%s", buf.String())
	}
}

// fs push 版本冲突原样透传 CONFLICT（不重试、不吞类别）。
func TestFsPushConflictPropagates(t *testing.T) {
	g := newFsTestGateway(t, "")
	g.callError = "CONFLICT: push expected_version does not match current target"
	op := mustOp(t, "fs.push")
	src := filepath.Join(t.TempDir(), "p.txt")
	if err := os.WriteFile(src, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := op.Run(&Env{Gateway: g.srv.URL, Token: "a", Stdout: io.Discard},
		map[string]string{"path": src, "dest": "/srv/dest.bin", "lease": "L.1",
			"if_exists": "replace", "expected_version": "sha256:stale"})
	if err == nil || !proto.Is(err, proto.CONFLICT) {
		t.Fatalf("err=%v want CONFLICT", err)
	}
}

// 上传失败（网关 500）时不发起 push 调用：轴表「上传失败不发起 push 调用」。
// 改坏顺序（先调用后上传）会红。
func TestFsPushUploadFailureSkipsCall(t *testing.T) {
	g := newFsTestGateway(t, "")
	g.uploadFails = true
	op := mustOp(t, "fs.push")
	src := filepath.Join(t.TempDir(), "p.txt")
	if err := os.WriteFile(src, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := op.Run(&Env{Gateway: g.srv.URL, Token: "a", Stdout: io.Discard},
		map[string]string{"path": src, "dest": "/srv/dest.bin", "lease": "L.1"})
	if err == nil || !strings.Contains(err.Error(), "STORAGE_FULL") {
		t.Fatalf("err=%v want STORAGE_FULL", err)
	}
	if len(g.calls()) != 0 {
		t.Fatalf("push call issued after upload failure: %v", g.calls())
	}
}

// callFailureText 把节点错误原文还原成结构化错误码；无冒号结构保原文走
// INTERNAL。改坏还原逻辑（吞掉 CONFLICT 类别）会红。
func TestCallFailureText(t *testing.T) {
	err := callFailureText("CONFLICT: push target already exists")
	if !proto.Is(err, proto.CONFLICT) || err.Error() != "CONFLICT: push target already exists" {
		t.Fatalf("err=%v", err)
	}
	if err := callFailureText("CANCELED"); !proto.Is(err, proto.INTERNAL) || !strings.Contains(err.Error(), "CANCELED") {
		t.Fatalf("err=%v", err)
	}
}

// MCP 工具表暴露 fs_pull/fs_push 且不接受 --out（落盘位置由 MCP 决定）。
// 改坏工具表注册或参数剔除会红。
func TestMCPFsToolsListedAndOutExcluded(t *testing.T) {
	tools := mcpTools()
	found := map[string]bool{}
	for _, tl := range tools {
		found[tl.Name] = true
		if tl.Name == "fs_pull" {
			if _, ok := tl.InputSchema["properties"].(map[string]any)["out"]; ok {
				t.Fatalf("fs_pull must not expose out: %v", tl.InputSchema)
			}
		}
	}
	if !found["fs_pull"] || !found["fs_push"] {
		t.Fatalf("fs tools missing from mcp list: %v", found)
	}
}

func TestFsSyncNonterminalKeepsCallID(t *testing.T) {
	for _, status := range []string{proto.RESULT_UNKNOWN, proto.CallRunning} {
		for _, tool := range []string{"pull", "push"} {
			t.Run(status+"/"+tool, func(t *testing.T) {
				g := newFsTestGateway(t, "")
				g.callStatus = status
				if status == proto.RESULT_UNKNOWN {
					g.callError = proto.RESULT_UNKNOWN
				}
				source := filepath.Join(t.TempDir(), "source")
				if err := os.WriteFile(source, []byte("x"), 0600); err != nil {
					t.Fatal(err)
				}
				err := mustOp(t, "fs."+tool).Run(&Env{Gateway: g.srv.URL, Token: "agent", Stdout: io.Discard}, map[string]string{"lease": "L.1", "path": source, "out": filepath.Join(t.TempDir(), "out"), "dest": "/destination"})
				calls := g.calls()
				if len(calls) != 1 {
					t.Fatalf("calls=%v", calls)
				}
				id, _ := calls[0]["call_id"].(string)
				if id == "" || err == nil || !strings.Contains(err.Error(), id) || !strings.Contains(err.Error(), proto.RESULT_UNKNOWN) || !strings.Contains(err.Error(), "aru call result --id "+id) || strings.Contains(err.Error(), "INTERNAL") {
					t.Fatalf("id=%s err=%v", id, err)
				}
				if !strings.Contains(err.Error(), "returned status "+status) || strings.Contains(err.Error(), "response was lost") {
					t.Fatalf("nonterminal response misreported: %v", err)
				}
			})
		}
	}
}
