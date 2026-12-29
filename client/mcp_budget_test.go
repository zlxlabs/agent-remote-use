package client

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// MCP lease_acquire 排队等待截到返回预算减 5 秒余量：wait 超过预算时
// （45 秒预算下 wait_seconds=40），未超的原样保留，不传仍无 wait_seconds 字段。
// 断言的是假网关实际收到的请求体（producer payload）。改坏 clampLeaseWaitUntil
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
	fixedNow := time.Now()
	now := func() time.Time { return fixedNow }
	cases := []struct {
		name        string
		wait        any
		wantSeconds any // float64（JSON 反序列化）或 nil（字段缺失）
	}{
		{"wait beyond budget clamped", "10m", float64(40)},
		{"wait within budget kept", "30s", float64(30)},
		{"no wait stays omitted", nil, nil},
	}
	for i, tc := range cases {
		args := map[string]any{"device": "mac1", "holder": "budget-t", "resource": "echo"}
		if tc.wait != nil {
			args["wait"] = tc.wait
		}
		result, re := callToolWithClock(env, mustJSON(t, map[string]any{
			"name": "lease_acquire", "arguments": args,
		}), nil, mcpReturnBudget, now)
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
	result, re := callToolWithClock(env, mustJSON(t, map[string]any{
		"name": "lease_acquire",
		"arguments": map[string]any{
			"device": "mac1", "holder": "budget-t", "resource": "echo", "wait": "notaduration",
		},
	}), nil, mcpReturnBudget, now)
	if re != nil || !result.IsError || !strings.Contains(result.Content[0].Text, "invalid duration") {
		t.Fatalf("invalid wait want op.Run error, got rpc=%v result=%+v", re, result)
	}
}

// The original POST waits at the gateway and keeps the terminal response shape.
func TestMCPDeviceCallBudgetUsesOneBoundedPOST(t *testing.T) {
	var mu sync.Mutex
	var postBodies []string
	var postWait []string
	var getCalls int
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/calls", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		postBodies = append(postBodies, string(b))
		postWait = append(postWait, r.URL.Query().Get("wait_ms"))
		mu.Unlock()
		_, _ = w.Write([]byte(`{"call_id":"c_budget","status":"SUCCEEDED","result":"echo: hi"}`))
	})
	mux.HandleFunc("GET /v1/calls/c_budget", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		getCalls++
		mu.Unlock()
		w.WriteHeader(http.StatusInternalServerError)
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
	}, 2*time.Second)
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
	wait, err := strconv.Atoi(postWait[0])
	if err != nil || wait <= 0 || wait >= 2000 || strings.Contains(postBodies[0], `"wait":false`) || !strings.Contains(postBodies[0], `"call_id":"c_budget"`) {
		t.Fatalf("POST wait_ms=%q body=%s", postWait[0], postBodies[0])
	}
	if getCalls != 0 {
		t.Fatalf("unexpected client polling: GETs=%d", getCalls)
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
	}, 150*time.Millisecond)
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

// The gateway's RESULT_UNKNOWN is preserved and does not trigger client polling.
func TestMCPDeviceCallBudgetPreservesResultUnknown(t *testing.T) {
	var mu sync.Mutex
	var postCount, getCount int
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/calls", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		mu.Lock()
		postCount++
		mu.Unlock()
		_, _ = w.Write([]byte(`{"call_id":"c_unknown","status":"RESULT_UNKNOWN"}`))
	})
	mux.HandleFunc("GET /v1/calls/c_unknown", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		getCount++
		mu.Unlock()
		w.WriteHeader(http.StatusInternalServerError)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	env := &Env{Gateway: srv.URL, Token: "agent", Stderr: io.Discard}
	result, re := deviceCallMCPWith(env, map[string]string{
		"lease": "L9", "resource": "echo", "tool": "echo",
		"params": `{}`, "call_id": "c_unknown",
	}, 100*time.Millisecond)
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
	if getCount != 0 {
		t.Fatalf("unexpected GET after RESULT_UNKNOWN: %d", getCount)
	}
}

// A gateway error while serving the bounded POST must include the submitted ID.
func TestMCPDeviceCallWaitFailureCarriesCallID(t *testing.T) {
	var mu sync.Mutex
	var postCount int
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/calls", func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		mu.Lock()
		postCount++
		mu.Unlock()
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"INTERNAL","message":"boom"}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	env := &Env{Gateway: srv.URL, Token: "agent", Stderr: io.Discard}
	result, re := deviceCallMCPWith(env, map[string]string{
		"lease": "L9", "resource": "echo", "tool": "echo",
		"params": `{}`, "call_id": "c_pollfail",
	}, 2*time.Second)
	if re != nil {
		t.Fatalf("rpc error: %+v", re)
	}
	if !result.IsError || !strings.Contains(result.Content[0].Text, "c_pollfail") || !strings.Contains(result.Content[0].Text, "INTERNAL") {
		t.Fatalf("want isError carrying call_id, got %+v", result)
	}
	mu.Lock()
	defer mu.Unlock()
	if postCount != 1 {
		t.Fatalf("POST count=%d want exactly 1 (poll failure must not resend)", postCount)
	}
}

// 首次 POST 已到网关但响应阻塞至端到端截止：返回 RESULT_UNKNOWN 与 call_id，
// 不重发。假网关断言收到的实际请求体和唯一 POST；改坏 POST Context 或失败映射会红。
func TestMCPDeviceCallBlockedPostReturnsUnknownOnce(t *testing.T) {
	const budget = 120 * time.Millisecond
	var mu sync.Mutex
	postCount := 0
	var postBody []byte
	postReceived := make(chan struct{}, 1)
	postCanceled := make(chan struct{}, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/calls", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		postCount++
		postBody = body
		mu.Unlock()
		postReceived <- struct{}{}
		<-r.Context().Done()
		postCanceled <- struct{}{}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	now := time.Now
	start := now()
	env := &Env{Gateway: srv.URL, Token: "agent", Stderr: io.Discard}
	done := make(chan struct {
		result mcpToolResult
		re     *rpcError
	}, 1)
	go func() {
		result, re := callToolWithClock(env, mustJSON(t, map[string]any{
			"name": "device_call", "arguments": map[string]any{
				"lease": "L9", "resource": "echo", "tool": "echo",
				"params": map[string]any{"message": "once"}, "call_id": "c_post_blocked",
			},
		}), nil, budget, now)
		done <- struct {
			result mcpToolResult
			re     *rpcError
		}{result, re}
	}()
	select {
	case <-postReceived:
	case <-time.After(2 * time.Second):
		t.Fatal("gateway did not receive the blocked POST")
	}
	var got struct {
		result mcpToolResult
		re     *rpcError
	}
	select {
	case got = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("MCP tool did not stop at its HTTP deadline")
	}
	select {
	case <-postCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("gateway request context was not canceled at the deadline")
	}
	if got.re != nil || got.result.IsError {
		t.Fatalf("uncertain POST must be a normal RESULT_UNKNOWN result: rpc=%+v result=%+v", got.re, got.result)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(got.result.Content[0].Text), &out); err != nil {
		t.Fatalf("result %q: %v", got.result.Content[0].Text, err)
	}
	if out["call_id"] != "c_post_blocked" || out["status"] != proto.RESULT_UNKNOWN ||
		!strings.Contains(out["note"].(string), "do not resend") ||
		!strings.Contains(out["note"].(string), "use call_id") {
		t.Fatalf("uncertain POST result shape: %s", got.result.Content[0].Text)
	}
	mu.Lock()
	defer mu.Unlock()
	if postCount != 1 {
		t.Fatalf("POST count=%d want exactly 1", postCount)
	}
	var req struct {
		CallID string         `json:"call_id"`
		Lease  string         `json:"lease_id"`
		Wait   bool           `json:"wait"`
		Params map[string]any `json:"params"`
	}
	if err := json.Unmarshal(postBody, &req); err != nil || req.CallID != "c_post_blocked" ||
		req.Lease != "L9" || req.Wait || req.Params["message"] != "once" {
		t.Fatalf("gateway producer payload=%s err=%v", postBody, err)
	}
	if elapsed := now().Sub(start); elapsed > budget+250*time.Millisecond {
		t.Fatalf("end-to-end POST budget exceeded: elapsed=%v budget=%v", elapsed, budget)
	}
}

func deviceCallMCPWith(env *Env, args map[string]string, budget time.Duration) (mcpToolResult, *rpcError) {
	now := time.Now
	return deviceCallMCPUntil(env, args, now().Add(budget), now)
}

// Consume the real HTTP wait_ms: the POST must finish before the absolute MCP
// deadline even when the server uses the full requested wait.
func TestMCPDeviceCallServerWaitLeavesResponseBudget(t *testing.T) {
	const budget = 400 * time.Millisecond
	var postCount, getCount int
	var postBody []byte
	var requested time.Duration
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/calls", func(w http.ResponseWriter, r *http.Request) {
		postCount++
		postBody, _ = io.ReadAll(r.Body)
		ms, err := strconv.Atoi(r.URL.Query().Get("wait_ms"))
		if err != nil || ms <= 0 || ms >= int(budget.Milliseconds()) {
			t.Errorf("invalid requested wait: query=%q err=%v", r.URL.RawQuery, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		requested = time.Duration(ms) * time.Millisecond
		timer := time.NewTimer(requested)
		defer timer.Stop()
		select {
		case <-r.Context().Done():
			t.Error("server wait consumed the response budget")
		case <-timer.C:
			_, _ = w.Write([]byte(`{"call_id":"c_wait_budget","status":"RUNNING"}`))
		}
	})
	mux.HandleFunc("GET /v1/calls/c_wait_budget", func(w http.ResponseWriter, r *http.Request) {
		getCount++
		w.WriteHeader(http.StatusInternalServerError)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	start := time.Now()
	result, re := deviceCallMCPWith(&Env{Gateway: srv.URL, Token: "agent", Stderr: io.Discard}, map[string]string{
		"lease": "L9", "resource": "echo", "tool": "echo", "params": `{}`, "call_id": "c_wait_budget",
	}, budget)
	if re != nil || result.IsError {
		t.Fatalf("deadline should return a normal running result: rpc=%+v result=%+v", re, result)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(result.Content[0].Text), &out); err != nil ||
		out["call_id"] != "c_wait_budget" || out["status"] != "RUNNING" ||
		!strings.Contains(out["note"].(string), "MCP_BUDGET_RUNNING") {
		t.Fatalf("budget result=%s err=%v", result.Content[0].Text, err)
	}
	srv.Close() // All captured producer data is now stable, including under -race.
	if postCount != 1 || getCount != 0 {
		t.Fatalf("gateway requests POST=%d GET=%d want 1 and 0", postCount, getCount)
	}
	var req map[string]any
	if err := json.Unmarshal(postBody, &req); err != nil || req["call_id"] != "c_wait_budget" || req["wait"] == false {
		t.Fatalf("gateway POST payload=%s err=%v", postBody, err)
	}
	if elapsed := time.Since(start); elapsed < requested || elapsed > budget+250*time.Millisecond {
		t.Fatalf("HTTP wait not honored: elapsed=%v requested=%v budget=%v", elapsed, requested, budget)
	}
}

// lease_acquire POST 到截止仍无响应时返回 RESULT_UNKNOWN，不得翻译成 BUSY；
// 真实 wait_seconds 与唯一 POST 由网关收到的 payload 锁定。
func TestMCPLeaseAcquireBlockedPostReturnsUnknown(t *testing.T) {
	const budget = 120 * time.Millisecond
	var mu sync.Mutex
	postCount := 0
	var postBody []byte
	postReceived := make(chan struct{}, 1)
	postCanceled := make(chan struct{}, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/leases", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		postCount++
		postBody = body
		mu.Unlock()
		postReceived <- struct{}{}
		<-r.Context().Done()
		postCanceled <- struct{}{}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	now := time.Now
	start := now()
	done := make(chan struct {
		result mcpToolResult
		re     *rpcError
	}, 1)
	go func() {
		result, re := callToolWithClock(&Env{Gateway: srv.URL, Token: "agent", Stderr: io.Discard}, mustJSON(t, map[string]any{
			"name": "lease_acquire", "arguments": map[string]any{
				"device": "mac1", "holder": "budget-t", "resource": "echo", "wait": "10m",
			},
		}), nil, budget, now)
		done <- struct {
			result mcpToolResult
			re     *rpcError
		}{result, re}
	}()
	select {
	case <-postReceived:
	case <-time.After(2 * time.Second):
		t.Fatal("gateway did not receive lease POST")
	}
	var got struct {
		result mcpToolResult
		re     *rpcError
	}
	select {
	case got = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("lease MCP tool did not stop at deadline")
	}
	select {
	case <-postCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("gateway lease request context was not canceled")
	}
	if got.re != nil || got.result.IsError {
		t.Fatalf("deadline lease result should be normal RESULT_UNKNOWN: rpc=%+v result=%+v", got.re, got.result)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(got.result.Content[0].Text), &out); err != nil || out["status"] != proto.RESULT_UNKNOWN ||
		!strings.Contains(out["note"].(string), "aru status or lease list") {
		t.Fatalf("lease uncertainty result=%s err=%v", got.result.Content[0].Text, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if postCount != 1 {
		t.Fatalf("lease POST count=%d want exactly 1", postCount)
	}
	var req map[string]any
	if err := json.Unmarshal(postBody, &req); err != nil || req["holder"] != "budget-t" || req["wait_seconds"] != nil {
		t.Fatalf("lease gateway payload=%s err=%v", postBody, err)
	}
	if elapsed := now().Sub(start); elapsed > budget+250*time.Millisecond {
		t.Fatalf("lease POST exceeded end-to-end budget: elapsed=%v budget=%v", elapsed, budget)
	}
}

// 网关在 wait 到点返回 BUSY 时保留原操作错误；不是把明确 BUSY 误判为传输未知。
func TestMCPLeaseAcquireBusyPassesThrough(t *testing.T) {
	var postCount int
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		postCount++
		body, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"code":"BUSY","message":"queue wait elapsed"}`))
	}))
	defer srv.Close()
	fixedNow := time.Now()
	result, re := callToolWithClock(&Env{Gateway: srv.URL, Token: "agent", Stderr: io.Discard}, mustJSON(t, map[string]any{
		"name": "lease_acquire", "arguments": map[string]any{
			"device": "mac1", "holder": "busy-t", "resource": "echo", "wait": "10m",
		},
	}), nil, mcpReturnBudget, func() time.Time { return fixedNow })
	if re != nil || !result.IsError || !strings.Contains(result.Content[0].Text, "BUSY") {
		t.Fatalf("gateway BUSY should pass through as operation error: rpc=%+v result=%+v", re, result)
	}
	var req map[string]any
	if err := json.Unmarshal(body, &req); err != nil || req["wait_seconds"] != float64(40) || postCount != 1 {
		t.Fatalf("BUSY producer payload=%s count=%d err=%v", body, postCount, err)
	}
}
