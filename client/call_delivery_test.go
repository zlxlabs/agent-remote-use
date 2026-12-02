package client

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// lostResponseGateway 收到 POST /v1/calls 后读完完整请求体、记录 call_id
// 与请求次数，然后直接断开连接（模拟「请求已送达、响应丢失」）。snapshot
// 返回（请求次数, 服务端收到的 call_id）。
func lostResponseGateway(t *testing.T) (*httptest.Server, func() (int, string)) {
	t.Helper()
	var mu sync.Mutex
	count := 0
	callID := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read failed", http.StatusBadRequest)
			return
		}
		var m map[string]any
		_ = json.Unmarshal(body, &m)
		id, _ := m["call_id"].(string)
		mu.Lock()
		count++
		callID = id
		mu.Unlock()
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijack support", http.StatusInternalServerError)
			return
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			return
		}
		_ = conn.Close()
	}))
	t.Cleanup(srv.Close)
	return srv, func() (int, string) {
		mu.Lock()
		defer mu.Unlock()
		return count, callID
	}
}

// rejectGateway 对每次 POST /v1/calls 返回明确的 HTTP status 与结构化
// proto 错误 JSON（网关明确拒收），并记录请求次数。
func rejectGateway(t *testing.T, status int, body string) (*httptest.Server, func() int) {
	t.Helper()
	var mu sync.Mutex
	count := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		mu.Lock()
		count++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, func() int {
		mu.Lock()
		defer mu.Unlock()
		return count
	}
}

func opByName(t *testing.T, name string) Op {
	t.Helper()
	for _, candidate := range Table() {
		if candidate.Name == name {
			return candidate
		}
	}
	t.Fatalf("operation %q missing", name)
	return Op{}
}

// 响应丢失后 CLI call 必须只发一次请求，且错误保留服务端收到的同一个
// call_id 与 RESULT_UNKNOWN。改坏 submitCall 的错误包装（直接返回 err）
// 或重发逻辑会红。
func TestCallCLIResponseLostKeepsCallID(t *testing.T) {
	srv, snapshot := lostResponseGateway(t)
	op := opByName(t, "call")
	err := op.Run(&Env{Gateway: srv.URL, Token: "agent", Stdout: io.Discard, Stderr: io.Discard}, map[string]string{
		"lease": "L1", "resource": "echo", "tool": "echo", "params": `{"message":"hi"}`,
	})
	if err == nil {
		t.Fatal("lost response must surface an error")
	}
	count, gotID := snapshot()
	if count != 1 {
		t.Fatalf("POST count=%d want exactly 1 (at-most-once)", count)
	}
	if gotID == "" {
		t.Fatal("gateway received no call_id")
	}
	if !strings.Contains(err.Error(), string(proto.RESULT_UNKNOWN)) {
		t.Fatalf("error must carry RESULT_UNKNOWN: %v", err)
	}
	if !strings.Contains(err.Error(), gotID) {
		t.Fatalf("error must carry the delivered call_id %s: %v", gotID, err)
	}
	if !strings.Contains(err.Error(), "do not resend") || !strings.Contains(err.Error(), "reconcile") {
		t.Fatalf("error must tell the caller how to reconcile: %v", err)
	}
	var pe *proto.Error
	if errors.As(err, &pe) {
		t.Fatalf("transport loss must not be reported as a structured gateway error: %v", err)
	}
}

// 响应丢失后 CLI exec 同样只发一次并保留 call_id。改坏 exec 的 submitCall
// 接线（回到裸 c.Do）会红。
func TestExecCLIResponseLostKeepsCallID(t *testing.T) {
	srv, snapshot := lostResponseGateway(t)
	op := opByName(t, "exec")
	err := op.Run(&Env{Gateway: srv.URL, Token: "agent", Stdout: io.Discard, Stderr: io.Discard}, map[string]string{
		"lease": "L1", "argv": "sleep\x00100",
	})
	if err == nil {
		t.Fatal("lost response must surface an error")
	}
	count, gotID := snapshot()
	if count != 1 {
		t.Fatalf("POST count=%d want exactly 1 (at-most-once)", count)
	}
	if gotID == "" || !strings.Contains(err.Error(), gotID) {
		t.Fatalf("error must carry the delivered call_id %s: %v", gotID, err)
	}
	if !strings.Contains(err.Error(), string(proto.RESULT_UNKNOWN)) {
		t.Fatalf("error must carry RESULT_UNKNOWN: %v", err)
	}
}

// 响应丢失后 CLI fs pull（fsCallSync）同样只发一次并保留 call_id；错误
// 发生在调用提交阶段，走不到文件下载。改坏 fsCallSync 的 submitCall 接线会红。
func TestFSPullCLIResponseLostKeepsCallID(t *testing.T) {
	srv, snapshot := lostResponseGateway(t)
	op := opByName(t, "fs.pull")
	err := op.Run(&Env{Gateway: srv.URL, Token: "agent", Stdout: io.Discard, Stderr: io.Discard}, map[string]string{
		"lease": "L1", "path": "/data/report.txt", "out": t.TempDir() + "/report.txt",
	})
	if err == nil {
		t.Fatal("lost response must surface an error")
	}
	count, gotID := snapshot()
	if count != 1 {
		t.Fatalf("POST count=%d want exactly 1 (at-most-once)", count)
	}
	if gotID == "" || !strings.Contains(err.Error(), gotID) {
		t.Fatalf("error must carry the delivered call_id %s: %v", gotID, err)
	}
	if !strings.Contains(err.Error(), string(proto.RESULT_UNKNOWN)) {
		t.Fatalf("error must carry RESULT_UNKNOWN: %v", err)
	}
}

// 响应丢失后 MCP device_exec 返回正常（非 isError）的 RESULT_UNKNOWN 结果，
// call_id 与服务端收到的一致，且只发一次。改坏 deviceExecMCP 的
// UncertainCallError 分支会红。
func TestDeviceExecMCPResponseLostKeepsCallID(t *testing.T) {
	srv, snapshot := lostResponseGateway(t)
	env := &Env{Gateway: srv.URL, Token: "agent", Stderr: io.Discard}
	result, re := callTool(env, mustJSON(t, map[string]any{
		"name": "device_exec", "arguments": map[string]any{
			"lease": "L1", "argv": []string{"sleep", "100"},
		},
	}), nil)
	if re != nil {
		t.Fatalf("RESULT_UNKNOWN is a normal result, not an rpc error: %+v", re)
	}
	if result.IsError {
		t.Fatalf("RESULT_UNKNOWN must not be isError: %+v", result)
	}
	text := result.Content[0].Text
	count, gotID := snapshot()
	if count != 1 {
		t.Fatalf("POST count=%d want exactly 1 (at-most-once)", count)
	}
	if gotID == "" || !strings.Contains(text, gotID) {
		t.Fatalf("result text must carry the delivered call_id %s: %s", gotID, text)
	}
	if !strings.Contains(text, string(proto.RESULT_UNKNOWN)) {
		t.Fatalf("result text must carry RESULT_UNKNOWN: %s", text)
	}
	if !strings.Contains(text, "do not resend") {
		t.Fatalf("result text must warn against resending: %s", text)
	}
}

// 网关明确返回 409 结构化错误时，CLI call 保持原有错误语义（*proto.Error，
// CONFLICT），不误报 RESULT_UNKNOWN。改坏 submitCall 的 proto.Error 分支会红。
func TestCallCLIStructuredErrorNotResultUnknown(t *testing.T) {
	srv, countFn := rejectGateway(t, http.StatusConflict, `{"error":"CONFLICT","message":"call id reused"}`)
	op := opByName(t, "call")
	err := op.Run(&Env{Gateway: srv.URL, Token: "agent", Stdout: io.Discard, Stderr: io.Discard}, map[string]string{
		"lease": "L1", "resource": "echo", "tool": "echo", "params": `{}`,
	})
	if err == nil {
		t.Fatal("structured rejection must surface an error")
	}
	var pe *proto.Error
	if !errors.As(err, &pe) {
		t.Fatalf("gateway rejection must stay a structured proto error: %v", err)
	}
	if pe.Code != proto.CONFLICT {
		t.Fatalf("code=%s want CONFLICT", pe.Code)
	}
	if strings.Contains(err.Error(), string(proto.RESULT_UNKNOWN)) {
		t.Fatalf("definitive gateway rejection must not be RESULT_UNKNOWN: %v", err)
	}
	if n := countFn(); n != 1 {
		t.Fatalf("POST count=%d want exactly 1 (no retry)", n)
	}
}

// 网关明确返回 400 结构化错误时，MCP device_exec 保持 isError 的原错误文本，
// 不误报 RESULT_UNKNOWN。改坏 deviceExecMCP 的 proto.Error 分支会红。
func TestDeviceExecMCPStructuredErrorNotResultUnknown(t *testing.T) {
	srv, countFn := rejectGateway(t, http.StatusBadRequest, `{"error":"BAD_REQUEST","message":"lease unknown"}`)
	env := &Env{Gateway: srv.URL, Token: "agent", Stderr: io.Discard}
	result, re := callTool(env, mustJSON(t, map[string]any{
		"name": "device_exec", "arguments": map[string]any{
			"lease": "L1", "argv": []string{"sleep", "100"},
		},
	}), nil)
	if re != nil {
		t.Fatalf("tool errors go into content, not rpc error: %+v", re)
	}
	if !result.IsError {
		t.Fatalf("definitive gateway rejection must be isError: %+v", result)
	}
	text := result.Content[0].Text
	if !strings.Contains(text, proto.BAD_REQUEST) {
		t.Fatalf("error text must carry the gateway code: %s", text)
	}
	if strings.Contains(text, string(proto.RESULT_UNKNOWN)) {
		t.Fatalf("definitive gateway rejection must not be RESULT_UNKNOWN: %s", text)
	}
	if n := countFn(); n != 1 {
		t.Fatalf("POST count=%d want exactly 1 (no retry)", n)
	}
}
