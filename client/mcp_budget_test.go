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

func deviceCallMCPWith(env *Env, args map[string]string, budget, interval time.Duration) (mcpToolResult, *rpcError) {
	now := time.Now
	return deviceCallMCPUntil(env, args, now().Add(budget), interval, now)
}

// 轮询 GET 阻塞跨过同一截止时间时返回最后已知 RUNNING，而不是继续等待
// HTTP 默认 60 秒；请求次数和实际 POST 载荷均由假网关断言。
func TestMCPDeviceCallBlockedFinalPollReturnsRunning(t *testing.T) {
	const budget = 200 * time.Millisecond
	var mu sync.Mutex
	postCount, getCount := 0, 0
	var postBody []byte
	getReceived := make(chan struct{}, 1)
	getCanceled := make(chan struct{}, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/calls", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		postCount++
		postBody = body
		mu.Unlock()
		_, _ = w.Write([]byte(`{"call_id":"c_last_get","status":"RUNNING"}`))
	})
	mux.HandleFunc("GET /v1/calls/c_last_get", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		getCount++
		mu.Unlock()
		getReceived <- struct{}{}
		<-r.Context().Done()
		getCanceled <- struct{}{}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	now := time.Now
	start := now()
	result, re := deviceCallMCPWith(&Env{Gateway: srv.URL, Token: "agent", Stderr: io.Discard}, map[string]string{
		"lease": "L9", "resource": "echo", "tool": "echo", "params": `{}`, "call_id": "c_last_get",
	}, budget, time.Millisecond)
	if re != nil || result.IsError {
		t.Fatalf("deadline poll should return a normal running result: rpc=%+v result=%+v", re, result)
	}
	select {
	case <-getReceived:
	default:
		t.Fatal("no poll GET reached the gateway")
	}
	select {
	case <-getCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("last poll request was not canceled at shared deadline")
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(result.Content[0].Text), &out); err != nil ||
		out["call_id"] != "c_last_get" || out["status"] != "RUNNING" ||
		!strings.Contains(out["note"].(string), "MCP_BUDGET_RUNNING") {
		t.Fatalf("budget result=%s err=%v", result.Content[0].Text, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if postCount != 1 || getCount != 1 {
		t.Fatalf("gateway requests POST=%d GET=%d want 1 each", postCount, getCount)
	}
	var req map[string]any
	if err := json.Unmarshal(postBody, &req); err != nil || req["call_id"] != "c_last_get" || req["wait"] != false {
		t.Fatalf("gateway POST payload=%s err=%v", postBody, err)
	}
	if elapsed := now().Sub(start); elapsed > budget+250*time.Millisecond {
		t.Fatalf("total POST+poll budget exceeded: elapsed=%v budget=%v", elapsed, budget)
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
