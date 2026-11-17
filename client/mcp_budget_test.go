package client

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// MCP lease_acquire 排队等待截断到返回预算：wait 超过 45 秒截为 45 秒
// （wait_seconds=45），未超的原样保留，不传仍无 wait_seconds 字段。
// 断言的是假网关实际收到的请求体（producer payload）。改坏 clampLeaseWait
// 或 callTool 的截断挂载点会红。
func TestMCPLeaseAcquireWaitClampedToBudget(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
		_, _ = w.Write([]byte(`{"lease_id":"L-budget","resources":["echo"]}`))
	}))
	defer srv.Close()

	env := &Env{Gateway: srv.URL, Token: "agent", Stderr: io.Discard}
	cases := []struct {
		name        string
		wait        any
		wantSeconds any // float64（JSON 反序列化）或 nil（字段缺失）
	}{
		{"wait beyond budget clamped", "10m", float64(45)},
		{"wait within budget kept", "30s", float64(30)},
		{"no wait stays omitted", nil, nil},
	}
	for i, tc := range cases {
		args := map[string]any{"device": "mac1", "holder": "budget-t", "resource": "echo"}
		if tc.wait != nil {
			args["wait"] = tc.wait
		}
		result, re := callTool(env, mustJSON(t, map[string]any{
			"name": "lease_acquire", "arguments": args,
		}), nil)
		if re != nil {
			t.Fatalf("case %s: rpc error %+v", tc.name, re)
		}
		if result.IsError {
			t.Fatalf("case %s: isError %s", tc.name, result.Content[0].Text)
		}
		mu.Lock()
		body := bodies[i]
		mu.Unlock()
		var req map[string]any
		if err := json.Unmarshal([]byte(body), &req); err != nil {
			t.Fatalf("case %s: gateway request body %s: %v", tc.name, body, err)
		}
		if got := req["wait_seconds"]; got != tc.wantSeconds {
			t.Fatalf("case %s: gateway saw wait_seconds=%v want=%v body=%s", tc.name, got, tc.wantSeconds, body)
		}
	}
	// 非法 wait 不在 MCP 层拦截，由 op.Run 报同样的错（fail fast 不新增校验）。
	result, re := callTool(env, mustJSON(t, map[string]any{
		"name": "lease_acquire",
		"arguments": map[string]any{
			"device": "mac1", "holder": "budget-t", "resource": "echo", "wait": "notaduration",
		},
	}), nil)
	if re != nil || !result.IsError || !strings.Contains(result.Content[0].Text, "invalid duration") {
		t.Fatalf("invalid wait want op.Run error, got rpc=%v result=%+v", re, result)
	}
}

// MCP device_call 预算内到终态：wait=false 发起（POST 恰好一次），进程内
// 轮询 GET /v1/calls/<id> 直到 SUCCEEDED，返回网关投影原形状（与 op.Run
// 输出同字段）。改坏 deviceCallMCP 的请求组装、轮询循环或终态返回会红。
func TestMCPDeviceCallBudgetPollsUntilTerminal(t *testing.T) {
	var mu sync.Mutex
	var postBodies []string
	var getCalls int
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/calls", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		postBodies = append(postBodies, string(b))
		mu.Unlock()
		_, _ = w.Write([]byte(`{"call_id":"c_budget","status":"RUNNING"}`))
	})
	mux.HandleFunc("GET /v1/calls/c_budget", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		getCalls++
		n := getCalls
		mu.Unlock()
		if n == 1 {
			_, _ = w.Write([]byte(`{"call_id":"c_budget","status":"RUNNING"}`))
			return
		}
		_, _ = w.Write([]byte(`{"call_id":"c_budget","status":"SUCCEEDED","result":"echo: hi"}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	env := &Env{Gateway: srv.URL, Token: "agent", Stderr: io.Discard}
	result, re := deviceCallMCPWith(env, map[string]string{
		"lease":    "L9",
		"resource": "echo",
		"tool":     "echo",
		"params":   `{"message":"hi"}`,
		"call_id":  "c_budget",
	}, 2*time.Second, 10*time.Millisecond)
	if re != nil {
		t.Fatalf("rpc error: %+v", re)
	}
	if result.IsError {
		t.Fatalf("terminal result must not be isError: %s", result.Content[0].Text)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(postBodies) != 1 {
		t.Fatalf("POST /v1/calls count=%d want exactly 1", len(postBodies))
	}
	if !strings.Contains(postBodies[0], `"wait":false`) {
		t.Fatalf("POST body missing wait:false: %s", postBodies[0])
	}
	if getCalls < 1 {
		t.Fatalf("no poll GET, getCalls=%d", getCalls)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(result.Content[0].Text), &out); err != nil {
		t.Fatalf("result text %q: %v", result.Content[0].Text, err)
	}
	if out["call_id"] != "c_budget" || out["status"] != "SUCCEEDED" || out["result"] != "echo: hi" {
		t.Fatalf("terminal result shape: %s", result.Content[0].Text)
	}
}

// MCP device_call 一直 RUNNING：预算到点返回 call_id + RUNNING + note
// （MCP_BUDGET_RUNNING 可 grep），POST 仍恰好一次，预算真实生效。
// 改坏预算判定（立即返回 / 永不返回 / note 文案丢失）会红。
func TestMCPDeviceCallBudgetReturnsRunningNote(t *testing.T) {
	var mu sync.Mutex
	var postCount int
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/calls", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		mu.Lock()
		postCount++
		mu.Unlock()
		_, _ = w.Write([]byte(`{"call_id":"c_run","status":"RUNNING"}`))
	})
	mux.HandleFunc("GET /v1/calls/c_run", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"call_id":"c_run","status":"RUNNING"}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	env := &Env{Gateway: srv.URL, Token: "agent", Stderr: io.Discard}
	start := time.Now()
	result, re := deviceCallMCPWith(env, map[string]string{
		"lease": "L9", "resource": "echo", "tool": "echo",
		"params": `{}`, "call_id": "c_run",
	}, 150*time.Millisecond, 20*time.Millisecond)
	if re != nil {
		t.Fatalf("rpc error: %+v", re)
	}
	if result.IsError {
		t.Fatalf("RUNNING at budget is a normal result, not isError: %s", result.Content[0].Text)
	}
	text := result.Content[0].Text
	if !strings.Contains(text, `"call_id":"c_run"`) ||
		!strings.Contains(text, `"status":"RUNNING"`) ||
		!strings.Contains(text, "MCP_BUDGET_RUNNING") ||
		!strings.Contains(text, "poll with call_result") {
		t.Fatalf("budget RUNNING shape: %s", text)
	}
	mu.Lock()
	defer mu.Unlock()
	if postCount != 1 {
		t.Fatalf("POST count=%d want exactly 1", postCount)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("return budget not enforced, elapsed=%v", elapsed)
	}
}

// MCP device_call 预算到点时保留最后一次实际状态：POST 回 RUNNING、GET
// 一直回 RESULT_UNKNOWN 后，返回 RESULT_UNKNOWN 且 POST 恰好一次。改坏预算
// 到期分支把状态固定为 RUNNING 会红。
func TestMCPDeviceCallBudgetPreservesResultUnknown(t *testing.T) {
	var mu sync.Mutex
	var postCount, getCount int
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/calls", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		mu.Lock()
		postCount++
		mu.Unlock()
		_, _ = w.Write([]byte(`{"call_id":"c_unknown","status":"RUNNING"}`))
	})
	mux.HandleFunc("GET /v1/calls/c_unknown", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		getCount++
		mu.Unlock()
		_, _ = w.Write([]byte(`{"call_id":"c_unknown","status":"RESULT_UNKNOWN"}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	env := &Env{Gateway: srv.URL, Token: "agent", Stderr: io.Discard}
	result, re := deviceCallMCPWith(env, map[string]string{
		"lease": "L9", "resource": "echo", "tool": "echo",
		"params": `{}`, "call_id": "c_unknown",
	}, 100*time.Millisecond, 10*time.Millisecond)
	if re != nil {
		t.Fatalf("rpc error: %+v", re)
	}
	if result.IsError {
		t.Fatalf("RESULT_UNKNOWN at budget is a normal result, not isError: %s", result.Content[0].Text)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(result.Content[0].Text), &out); err != nil {
		t.Fatalf("result text %q: %v", result.Content[0].Text, err)
	}
	note, _ := out["note"].(string)
	if out["call_id"] != "c_unknown" || out["status"] != "RESULT_UNKNOWN" ||
		!strings.Contains(note, "MCP_BUDGET_RUNNING") ||
		!strings.Contains(note, "poll with call_result") {
		t.Fatalf("budget result must preserve RESULT_UNKNOWN and continuation note: %s", result.Content[0].Text)
	}
	mu.Lock()
	defer mu.Unlock()
	if postCount != 1 {
		t.Fatalf("POST count=%d want exactly 1", postCount)
	}
	if getCount == 0 {
		t.Fatal("no poll GET; expected gateway RESULT_UNKNOWN")
	}
}

// MCP device_call 轮询读失败：错误文本带 call_id，让 Agent 用 call_result
// 续查；调用不重发（POST 恰好一次）。改坏轮询错误路径或重发调用会红。
func TestMCPDeviceCallPollFailureCarriesCallID(t *testing.T) {
	var mu sync.Mutex
	var postCount int
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/calls", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		mu.Lock()
		postCount++
		mu.Unlock()
		_, _ = w.Write([]byte(`{"call_id":"c_pollfail","status":"RUNNING"}`))
	})
	mux.HandleFunc("GET /v1/calls/c_pollfail", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"code":"INTERNAL","message":"boom"}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	env := &Env{Gateway: srv.URL, Token: "agent", Stderr: io.Discard}
	result, re := deviceCallMCPWith(env, map[string]string{
		"lease": "L9", "resource": "echo", "tool": "echo",
		"params": `{}`, "call_id": "c_pollfail",
	}, 2*time.Second, 10*time.Millisecond)
	if re != nil {
		t.Fatalf("rpc error: %+v", re)
	}
	if !result.IsError || !strings.Contains(result.Content[0].Text, "c_pollfail") {
		t.Fatalf("want isError carrying call_id, got %+v", result)
	}
	mu.Lock()
	defer mu.Unlock()
	if postCount != 1 {
		t.Fatalf("POST count=%d want exactly 1 (poll failure must not resend)", postCount)
	}
}
