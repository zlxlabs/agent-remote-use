package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/adapter/echo"
	echodecl "github.com/zlxlabs/agent-remote-use/adapter/echo/decl"
	"github.com/zlxlabs/agent-remote-use/client"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/node"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func timedCall(gw, tok, lease, resource string, params json.RawMessage) []byte {
	b, _ := json.Marshal(map[string]any{"call_id": "c_shared", "lease_id": lease, "resource": resource, "tool": "echo", "params": params})
	req, _ := http.NewRequest(http.MethodPost, gw+"/v1/calls", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 3 * time.Second}).Do(req)
	if err != nil {
		return []byte(err.Error())
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return raw
}

type holdInv struct{ rel chan struct{} }

func (h *holdInv) Invoke(tool string, params []byte) ([]byte, error) {
	<-h.rel
	b := append([]byte(`{"tool":"`+tool+`","params":`), params...)
	return append(b, '}'), nil
}

// echoDeclWithOther 返回注入了 other 动作的 echo 声明，网关 declRegistry
// 与节点测试桩必须共用同一声明：只改一侧会触发逐资源声明摘要 mismatch，
// 该资源被拒后无法获租（tool=other 的白名单通道就没了）。
func echoDeclWithOther() proto.AdapterDecl {
	d := echodecl.Declaration
	d.Actions = append(append([]proto.ActionDecl(nil), d.Actions...), proto.ActionDecl{Name: "other", Capability: "ui"})
	return d
}

// echoDeclInvoker 用 echoDeclWithOther 覆写声明，其余行为与 echo.Adapter 一致。
type echoDeclInvoker struct{ *echo.Adapter }

func (echoDeclInvoker) Decl() proto.AdapterDecl { return echoDeclWithOther() }

func TestCallIDReplayAndConflict(t *testing.T) {
	h := startGateway(t)
	for i := range h.g.decls {
		if h.g.decls[i].Resource == "echo" {
			h.g.decls[i] = echoDeclWithOther()
			break
		}
	}
	h.g.decls = append(h.g.decls, proto.AdapterDecl{Name: "echo2", Resource: "echo2", Actions: []proto.ActionDecl{{Name: "echo"}}})
	agent := h.createAgent(t, "mac1:echo", "mac1:echo2")
	nodeTok := h.addDevice(t, "mac1")
	ad := &echo.Adapter{}
	connected := make(chan struct{}, 4)
	n, err := node.New(node.Config{
		GatewayURL: h.url,
		Token:      nodeTok,
		Device:     "mac1",
		Adapters:   testInvokersWithDeclarations(h.g, map[string]node.Invoker{"echo": echoDeclInvoker{ad}, "echo2": nopInvoker{}}),
		Connected:  connected,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = n.Run(ctx) }()
	select {
	case <-connected:
	case <-ctx.Done():
		t.Fatal("node did not connect")
	}

	raw := acquireBody(t, h, agent, map[string]any{"holder": "t", "device": "mac1", "resource": "echo"}, http.StatusOK)
	var leaseOut struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(raw, &leaseOut); err != nil {
		t.Fatal(err)
	}
	params := json.RawMessage(`{"message":"hello-aru"}`)
	callBody := map[string]any{
		"call_id":  "c_replay",
		"lease_id": leaseOut.LeaseID,
		"resource": "echo",
		"tool":     "echo",
		"params":   params,
	}
	first := h.do(t, agent, "POST", "/v1/calls", callBody, http.StatusOK)
	var callOut struct {
		Status string          `json:"status"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(first, &callOut); err != nil {
		t.Fatal(err)
	}
	if callOut.Status != proto.CallSucceeded {
		t.Fatalf("status=%s body=%s", callOut.Status, first)
	}
	if !bytes.Contains(callOut.Result, []byte(`"hello-aru"`)) {
		t.Fatalf("result=%s", callOut.Result)
	}
	if ad.Invokes.Load() != 1 {
		t.Fatalf("invokes=%d", ad.Invokes.Load())
	}
	if ad.LastTool != "echo" || !bytes.Equal(ad.LastParams, params) {
		t.Fatalf("adapter got tool=%q params=%s", ad.LastTool, ad.LastParams)
	}

	second := h.do(t, agent, "POST", "/v1/calls", callBody, http.StatusOK)
	if !bytes.Equal(bytes.TrimSpace(first), bytes.TrimSpace(second)) {
		t.Fatalf("replay mismatch first=%s second=%s", first, second)
	}
	if ad.Invokes.Load() != 1 {
		t.Fatalf("replay invoked adapter again: %d", ad.Invokes.Load())
	}

	other := leaseIDFrom(t, acquireBody(t, h, agent, map[string]any{"device": "mac1", "resource": "echo2"}, http.StatusOK))
	variants := []struct {
		name  string
		field string
		value any
	}{
		{name: "lease", field: "lease_id", value: other},
		{name: "resource", field: "resource", value: "echo2"},
		{name: "tool", field: "tool", value: "other"},
		{name: "params", field: "params", value: json.RawMessage(`{"message":"other"}`)},
	}
	for _, variant := range variants {
		t.Run(variant.name, func(t *testing.T) {
			conflict := map[string]any{
				"call_id":  "c_replay",
				"lease_id": leaseOut.LeaseID,
				"resource": "echo",
				"tool":     "echo",
				"params":   params,
			}
			conflict[variant.field] = variant.value
			raw = h.do(t, agent, "POST", "/v1/calls", conflict, http.StatusConflict)
			var pe proto.Error
			if err := json.Unmarshal(raw, &pe); err != nil {
				t.Fatal(err)
			}
			if pe.Code != proto.CALL_ID_CONFLICT {
				t.Fatalf("want CALL_ID_CONFLICT got %s body=%s", pe.Code, raw)
			}
			if ad.Invokes.Load() != 1 {
				t.Fatalf("conflict invoked adapter: %d", ad.Invokes.Load())
			}
		})
	}
}

func TestCallIDIsolatedAcrossTokens(t *testing.T) {
	h := startGateway(t)
	a1, a2 := h.createAgent(t, "mac1:echo"), h.createAgent(t, "mac1:echo2")
	nodeTok := h.addDevice(t, "mac1")
	h.g.decls = append(h.g.decls, proto.AdapterDecl{Name: "echo2", Resource: "echo2", Actions: []proto.ActionDecl{{Name: "echo"}}})
	hold, connected := &holdInv{rel: make(chan struct{})}, make(chan struct{}, 1)
	n, err := node.New(node.Config{GatewayURL: h.url, Token: nodeTok, Device: "mac1", Adapters: testInvokersWithDeclarations(h.g, map[string]node.Invoker{"echo": hold, "echo2": hold}), Connected: connected})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = n.Run(ctx) }()
	select {
	case <-connected:
	case <-time.After(10 * time.Second):
		t.Fatal("connect")
	}
	watched := make(chan string, 4)
	h.g.mu.Lock()
	h.g.callWatched = watched
	h.g.mu.Unlock()
	var o1, o2 struct {
		ID string `json:"lease"`
	}
	_ = json.Unmarshal(acquireBody(t, h, a1, map[string]any{"holder": "t", "device": "mac1", "resource": "echo"}, 200), &o1)
	_ = json.Unmarshal(acquireBody(t, h, a2, map[string]any{"holder": "t", "device": "mac1", "resource": "echo2"}, 200), &o2)
	id1, _ := h.g.lookupToken(a1)
	id2, _ := h.g.lookupToken(a2)
	p1, p2 := json.RawMessage(`{"message":"alpha"}`), json.RawMessage(`{"message":"beta"}`)
	var wg sync.WaitGroup
	wg.Add(2)
	got := [2][]byte{}
	go func() { defer wg.Done(); got[0] = timedCall(h.url, a1, o1.ID, "echo", p1) }()
	go func() { defer wg.Done(); got[1] = timedCall(h.url, a2, o2.ID, "echo2", p2) }()
	for i := 0; i < 2; i++ {
		select {
		case <-watched:
		case <-time.After(10 * time.Second):
			t.Fatal("watch")
		}
	}
	close(hold.rel)
	wg.Wait()
	var response1, response2 struct {
		Status string `json:"status"`
		Result struct {
			Tool   string            `json:"tool"`
			Params map[string]string `json:"params"`
		} `json:"result"`
	}
	if err := json.Unmarshal(got[0], &response1); err != nil {
		t.Fatalf("decode token 1 call response: %v: %s", err, got[0])
	}
	if err := json.Unmarshal(got[1], &response2); err != nil {
		t.Fatalf("decode token 2 call response: %v: %s", err, got[1])
	}
	if response1.Status != "SUCCEEDED" || response1.Result.Tool != "echo" || response1.Result.Params["message"] != "alpha" || response2.Status != "SUCCEEDED" || response2.Result.Tool != "echo" || response2.Result.Params["message"] != "beta" {
		t.Fatalf("call results crossed tokens: t1=%s t2=%s", got[0], got[1])
	}
	r1, err := h.g.getCall(id1.tokenID, "c_shared")
	if err != nil {
		t.Fatal(err)
	}
	r2, err := h.g.getCall(id2.tokenID, "c_shared")
	if err != nil {
		t.Fatal(err)
	}
	var audit1, audit2 map[string]string
	if r1 == nil || r2 == nil || r1.TokenID != id1.tokenID || r2.TokenID != id2.tokenID || r1.CallID != "c_shared" || r2.CallID != "c_shared" {
		t.Fatalf("call rows crossed tokens: sqlite=%+v %+v", r1, r2)
	}
	if err := json.Unmarshal([]byte(r1.Params), &audit1); err != nil {
		t.Fatalf("decode token 1 audited params: %v: %s", err, r1.Params)
	}
	if err := json.Unmarshal([]byte(r2.Params), &audit2); err != nil {
		t.Fatalf("decode token 2 audited params: %v: %s", err, r2.Params)
	}
	if audit1["message"] != auditHMAC(h.g.auditSecretKey(), "alpha") || audit2["message"] != auditHMAC(h.g.auditSecretKey(), "beta") {
		t.Fatalf("call audit params must keep token-specific HMACs: t1=%s t2=%s", r1.Params, r2.Params)
	}
}

// ARU_CALL_TIMEOUT 已设置但非法时网关启动失败并报明错误，不静默回退默认值。
func TestCallTimeoutEnvInvalidFailsFast(t *testing.T) {
	dir := t.TempDir()
	if _, err := Init(dir); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ARU_CALL_TIMEOUT", "abc")
	if _, err := Open(dir, lease.SystemClock{}); !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("invalid ARU_CALL_TIMEOUT want BAD_REQUEST, got %v", err)
	}
	t.Setenv("ARU_CALL_TIMEOUT", "0")
	if _, err := Open(dir, lease.SystemClock{}); !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("zero ARU_CALL_TIMEOUT want BAD_REQUEST, got %v", err)
	}
	t.Setenv("ARU_CALL_TIMEOUT", "5")
	g, err := Open(dir, lease.SystemClock{})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	if g.callTimeout != 5*time.Second {
		t.Fatalf("callTimeout=%v want 5s", g.callTimeout)
	}
}

// cancelableInv 阻塞等待取消信号，模拟长 exec 调用；实现 callCanceler 供
// 节点 call_cancel 分发终止。
type cancelableInv struct {
	enter chan struct{}
	begin chan struct{}
}

func (c *cancelableInv) Invoke(tool string, params []byte) ([]byte, error) {
	c.enter <- struct{}{}
	<-c.begin
	return []byte(`{"ok":true}`), nil
}

func (c *cancelableInv) CancelCall(dispatchID string) bool {
	select {
	case c.begin <- struct{}{}:
		return true
	default:
		return false
	}
}

// aru call cancel：RUNNING 调用被取消（FAILED CANCELED），等待者立即返回，
// 节点收到 call_cancel 终止上游（这里由 invoker 的取消信号证明）。
// 改坏 cancelRunningCall 的条件更新或 WSCallCancel 分发会红。
func TestCallCancelTerminatesRunningCall(t *testing.T) {
	h := startGateway(t)
	agent := h.createAgentWithCaps(t, "exec", "mac1:desktop:agent-desktop", "mac1:exec")
	nodeTok := h.addDevice(t, "mac1")
	inv := &cancelableInv{enter: make(chan struct{}, 1), begin: make(chan struct{}, 1)}
	connected := make(chan struct{}, 1)
	n, err := node.New(node.Config{
		GatewayURL: h.url, Token: nodeTok, Device: "mac1",
		AllowExec: true, DataDir: t.TempDir(),
		Adapters:  testInvokersWithDeclarations(h.g, map[string]node.Invoker{"exec": inv, "desktop:agent-desktop": nopInvoker{}}),
		Connected: connected,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancelNode := context.WithCancel(context.Background())
	t.Cleanup(cancelNode)
	go func() { _ = n.Run(ctx) }()
	select {
	case <-connected:
	case <-time.After(10 * time.Second):
		t.Fatal("node did not connect")
	}

	var l struct {
		LeaseID string `json:"lease"`
	}
	_ = json.Unmarshal(acquireBody(t, h, agent, map[string]any{"holder": "t", "device": "mac1", "resources": []string{"desktop:agent-desktop", "exec"}}, 200), &l)

	type callResp struct {
		CallID string `json:"call_id"`
		Status string `json:"status"`
		Error  string `json:"error"`
	}
	callCh := make(chan []byte, 1)
	go func() {
		b, _ := json.Marshal(map[string]any{
			"call_id": "c_cancel", "lease_id": l.LeaseID, "resource": "exec",
			"tool": "exec", "params": map[string]any{"argv": []string{"true"}},
		})
		req, _ := http.NewRequest(http.MethodPost, h.url+"/v1/calls", bytes.NewReader(b))
		req.Header.Set("Authorization", "Bearer "+agent)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			callCh <- []byte(err.Error())
			return
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		callCh <- raw
	}()
	select {
	case <-inv.enter:
	case <-time.After(10 * time.Second):
		t.Fatal("upstream not entered")
	}

	raw := h.do(t, agent, "POST", "/v1/calls/c_cancel/cancel", map[string]any{"lease": l.LeaseID}, http.StatusOK)
	var cancelled callResp
	if err := json.Unmarshal(raw, &cancelled); err != nil {
		t.Fatal(err, string(raw))
	}
	if cancelled.Status != proto.CallFailed || cancelled.Error != "CANCELED" {
		t.Fatalf("cancel response=%+v", cancelled)
	}
	select {
	case out := <-callCh:
		var cr callResp
		if err := json.Unmarshal(out, &cr); err != nil {
			t.Fatal(err, string(out))
		}
		if cr.Status != proto.CallFailed || cr.Error != "CANCELED" {
			t.Fatalf("waiting caller got %+v", cr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("original call did not return after cancel")
	}
	// 幂等：再取消一次拿到已落库的终态。
	raw = h.do(t, agent, "POST", "/v1/calls/c_cancel/cancel", map[string]any{"lease": l.LeaseID}, http.StatusOK)
	if !bytes.Contains(raw, []byte("CANCELED")) {
		t.Fatalf("second cancel got %s", raw)
	}
}

// exec 类调用的服务端等待超时是 10 分钟（proto.ExecCallTimeout），其余动作
// 仍用全局 callTimeout；ARU_CALL_TIMEOUT 覆盖全局值但不改 exec 默认。
// 改坏 callTimeoutFor 的能力分支会红。
func TestExecCallWaitTimeout(t *testing.T) {
	h := startGateway(t)
	h.bindResourceAdapter(t, "mac1", "exec", "exec")
	h.bindResourceAdapter(t, "mac1", "echo", "echo")
	if got, err := h.g.callTimeoutFor("mac1", "exec", "exec"); err != nil || got != proto.ExecCallTimeout {
		t.Fatalf("exec timeout=%v err=%v, want %v", got, err, proto.ExecCallTimeout)
	}
	if got, err := h.g.callTimeoutFor("mac1", "echo", "echo"); err != nil || got != 60*time.Second {
		t.Fatalf("echo timeout=%v err=%v, want 60s", got, err)
	}
}

func TestCallIDUnaddressableRejected(t *testing.T) {
	h := startGateway(t)
	token := h.addDevice(t, "mac1")
	agent := h.createAgent(t, "mac1:echo")
	peer := dialFakeNode(t, h, "mac1", token, map[string]string{"echo": "echo"})
	lease := leaseIDFrom(t, acquireBody(t, h, agent, map[string]any{"device": "mac1", "resource": "echo"}, http.StatusOK))
	identity, err := h.g.lookupToken(agent)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"build/42", "a?b", "a#b", "..", " ", strings.Repeat("x", 129)} {
		raw := h.do(t, agent, http.MethodPost, "/v1/calls", map[string]any{"call_id": id, "lease_id": lease, "resource": "echo", "tool": "echo", "params": map[string]any{}, "wait": false}, http.StatusBadRequest)
		if errCode(t, raw) != proto.BAD_REQUEST {
			t.Fatalf("id=%q: %s", id, raw)
		}
		var response proto.Error
		if err := json.Unmarshal(raw, &response); err != nil {
			t.Fatal(err)
		}
		if response.Message != "call-id-unaddressable: call_id must start with an ASCII letter or digit, followed by ASCII letters, digits, ., _, :, or -; maximum length 128" {
			t.Fatalf("unexpected error message: %q", response.Message)
		}
		row, err := h.g.getCall(identity.tokenID, id)
		if err != nil || row != nil {
			t.Fatalf("id=%q row=%+v err=%v", id, row, err)
		}
	}
	// The initial lease grant precedes any possible call frame.
	if frame := peer.readFrame(t, "lease grant"); frame.Type != "lease_update" {
		t.Fatalf("unexpected frame: %+v", frame)
	}
	params := json.RawMessage(`{}`)
	if err := h.g.insertCall(callRow{TokenID: identity.tokenID, CallID: "build/42", DispatchID: "d_old", ParamsHash: callFingerprint(h.g.auditSecretKey(), leaseRawID(lease), "echo", "echo", params), LeaseID: leaseRawID(lease), Device: "mac1", Resource: "echo", Tool: "echo", Params: "{}", Status: proto.CallRunning}); err != nil {
		t.Fatal(err)
	}
	raw := h.do(t, agent, http.MethodPost, "/v1/calls", map[string]any{"call_id": "build/42", "lease_id": lease, "resource": "echo", "tool": "echo", "params": params, "wait": false}, http.StatusOK)
	if !bytes.Contains(raw, []byte(proto.CallRunning)) {
		t.Fatalf("legacy replay: %s", raw)
	}

	// Exercise the real client operation and its generated ID against the gateway.
	var output bytes.Buffer
	env := &client.Env{Gateway: h.url, Token: agent, Stdout: &output}
	var call, resultOp, cancelOp client.Op
	for _, op := range client.Table() {
		switch op.Name {
		case "call":
			call = op
		case "call result":
			resultOp = op
		case "call cancel":
			cancelOp = op
		}
	}
	done := make(chan error, 1)
	go func() {
		done <- call.Run(env, map[string]string{"lease": lease, "resource": "echo", "tool": "echo", "params": "{}"})
	}()
	var dispatched proto.WSMessage
	for dispatched.Type != "call" {
		dispatched = peer.readFrame(t, "generated call")
	}
	if !strings.HasPrefix(dispatched.CallID, "c_") {
		t.Fatalf("generated call: %+v", dispatched)
	}
	var query bytes.Buffer
	queryEnv := &client.Env{Gateway: h.url, Token: agent, Stdout: &query}
	if err := resultOp.Run(queryEnv, map[string]string{"id": dispatched.CallID}); err != nil {
		t.Fatal(err)
	}
	var got callResponse
	if err := json.Unmarshal(query.Bytes(), &got); err != nil || got.CallID != dispatched.CallID || got.Status != proto.CallRunning {
		t.Fatalf("query=%s err=%v", query.Bytes(), err)
	}
	query.Reset()
	if err := cancelOp.Run(queryEnv, map[string]string{"id": dispatched.CallID, "lease": lease}); err != nil {
		t.Fatal(err)
	}
	frame := peer.readFrame(t, "generated call cancel")
	if frame.Type != proto.WSCallCancel || frame.DispatchID != dispatched.DispatchID || frame.LeaseID != dispatched.LeaseID {
		t.Fatalf("cancel=%+v dispatch=%+v", frame, dispatched)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(output.Bytes(), &got); err != nil || got.CallID != dispatched.CallID || got.Status != proto.CallFailed {
		t.Fatalf("call=%s err=%v", output.Bytes(), err)
	}
	peer.expectSilence(t, "legacy replay and invalid IDs must not dispatch")
}

func TestCancelUnknownAfterExecutionTimeout(t *testing.T) {
	t.Setenv("ARU_CALL_TIMEOUT", "2")
	h := startGateway(t)
	token := h.addDevice(t, "mac1")
	agent := h.createAgent(t, "mac1:echo", "mac2:echo")
	peer := dialFakeNode(t, h, "mac1", token, map[string]string{"echo": "echo"})
	lease := leaseIDFrom(t, acquireBody(t, h, agent, map[string]any{"device": "mac1", "resource": "echo"}, http.StatusOK))
	body, err := json.Marshal(map[string]any{"call_id": "job-1.2:3", "lease_id": lease, "resource": "echo", "tool": "echo", "params": map[string]any{}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.url+"/v1/calls", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+agent)
	req.Header.Set("Content-Type", "application/json")
	done := make(chan error, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if resp != nil {
			resp.Body.Close()
		}
		done <- err
	}()
	var dispatched proto.WSMessage
	for dispatched.Type != "call" {
		dispatched = peer.readFrame(t, "dispatch")
	}
	cancel()
	if err := <-done; err == nil {
		t.Fatal("client request did not disconnect")
	}
	owner, err := h.g.lookupToken(agent)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.After(2 * time.Second)
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		h.g.mu.Lock()
		watch := h.g.callWaiters[dispatched.DispatchID]
		detached := watch == nil || watch.waiters == 0
		h.g.mu.Unlock()
		if detached {
			break
		}
		select {
		case <-deadline:
			t.Fatal("HTTP waiter did not detach")
		case <-tick.C:
		}
	}
	row, err := h.g.getCall(owner.tokenID, dispatched.CallID)
	if err != nil || row == nil || row.Status != proto.CallRunning {
		t.Fatalf("HTTP waiter changed persisted status: row=%+v err=%v", row, err)
	}
	callStatusIs(t, h, agent, dispatched.CallID, proto.CallRunning)
	status := h.do(t, agent, http.MethodGet, "/v1/calls/"+dispatched.CallID+"?wait_ms=5000", nil, http.StatusOK)
	var unknown callResponse
	if err := json.Unmarshal(status, &unknown); err != nil || unknown.CallID != dispatched.CallID || unknown.Status != proto.CallUnknown {
		t.Fatalf("server execution timeout did not wake the observer: %s, err=%v", status, err)
	}
	h.do(t, agent, http.MethodPost, "/v1/calls/"+dispatched.CallID+"/cancel", map[string]any{"lease": leaseRawID(lease) + ".wrong"}, http.StatusUnauthorized)
	h.addDevice(t, "mac2")
	h.declareResources(t, "mac2", "echo")
	setOnline(t, h, "mac2")
	otherLease := leaseIDFrom(t, acquireBody(t, h, agent, map[string]any{"device": "mac2", "resource": "echo"}, http.StatusOK))
	h.do(t, agent, http.MethodPost, "/v1/calls/"+dispatched.CallID+"/cancel", map[string]any{"lease": otherLease}, http.StatusUnauthorized)
	raw := h.do(t, agent, http.MethodPost, "/v1/calls/"+dispatched.CallID+"/cancel", map[string]any{"lease": lease}, http.StatusOK)
	var result callResponse
	if err := json.Unmarshal(raw, &result); err != nil || result.Status != proto.CallUnknown || result.CancelSent == nil || !*result.CancelSent {
		t.Fatalf("cancel=%s err=%v", raw, err)
	}
	frame := peer.readFrame(t, "cancel")
	if frame.Type != proto.WSCallCancel || frame.DispatchID != dispatched.DispatchID || frame.LeaseID != dispatched.LeaseID || frame.CallID != dispatched.CallID {
		t.Fatalf("dispatch=%+v cancel=%+v", dispatched, frame)
	}
	raw = h.do(t, agent, http.MethodPost, "/v1/calls/"+dispatched.CallID+"/cancel", map[string]any{"lease": lease}, http.StatusOK)
	if err := json.Unmarshal(raw, &result); err != nil || result.Status != proto.CallUnknown || result.CancelSent == nil || !*result.CancelSent {
		t.Fatalf("repeat cancel=%s err=%v", raw, err)
	}
	if again := peer.readFrame(t, "repeat cancel"); again.Type != proto.WSCallCancel || again.DispatchID != dispatched.DispatchID {
		t.Fatalf("repeat cancel frame=%+v", again)
	}
	peer.send(t, proto.WSMessage{Type: "call_result", DispatchID: dispatched.DispatchID, Status: proto.CallSucceeded, Result: json.RawMessage(`{"ok":true}`)})
	for {
		if msg := peer.readFrame(t, "result ack"); msg.Type == "call_result_ack" {
			break
		}
	}
	callStatusIs(t, h, agent, dispatched.CallID, proto.CallSucceeded)
	h.do(t, agent, http.MethodPost, "/v1/calls/"+dispatched.CallID+"/cancel", map[string]any{"lease": lease}, http.StatusOK)
	// A second dispatch provides a wire barrier: any illicit earlier cancel
	// would arrive before this call frame.
	h.do(t, agent, http.MethodPost, "/v1/calls", map[string]any{"call_id": "offline", "lease_id": lease, "resource": "echo", "tool": "echo", "params": map[string]any{}, "wait": false}, http.StatusOK)
	var offline proto.WSMessage
	for offline.Type != "call" {
		offline = peer.readFrame(t, "offline dispatch")
		if offline.Type == proto.WSCallCancel {
			t.Fatalf("unexpected extra cancel: %+v", offline)
		}
	}
	if offline.CallID != "offline" {
		t.Fatalf("unexpected call: %+v", offline)
	}
	if err := peer.conn.CloseNow(); err != nil {
		t.Fatal(err)
	}
	deadline = time.After(5 * time.Second)
	for {
		h.g.mu.Lock()
		connected := h.g.conns["mac1"] != nil
		h.g.mu.Unlock()
		if !connected {
			break
		}
		select {
		case <-deadline:
			t.Fatal("node did not disconnect")
		default:
		}
	}
	if _, err := transitionCalls(h.g.db, proto.CallUnknown, "", proto.CallUnknown, []string{proto.CallRunning}, `dispatch_id = ?`, offline.DispatchID); err != nil {
		t.Fatal(err)
	}
	raw = h.do(t, agent, http.MethodPost, "/v1/calls/offline/cancel", map[string]any{"lease": lease}, http.StatusOK)
	if err := json.Unmarshal(raw, &result); err != nil || result.Status != proto.CallUnknown || result.CancelSent == nil || *result.CancelSent {
		t.Fatalf("offline cancel=%s err=%v", raw, err)
	}
	wsctx, wsCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer wsCancel()
	conn, _, err := websocket.Dial(wsctx, "ws://"+h.url[len("http://"):]+"/v1/node/ws", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": []string{"Bearer " + token}}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	peer = &fakeNodeConn{conn: conn}
	if err := conn.Write(wsctx, websocket.MessageText, encodeTestHello(t, h.g, proto.WSMessage{Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: "mac1", BootID: "boot_inflight", ResourceAdapters: map[string]string{"echo": "echo"}, InflightDispatchIDs: []string{offline.DispatchID}})); err != nil {
		t.Fatal(err)
	}
	if hello := peer.readFrame(t, "reconnect hello"); hello.Type != "hello_ok" {
		t.Fatalf("hello=%+v", hello)
	}
	raw = h.do(t, agent, http.MethodPost, "/v1/calls/offline/cancel", map[string]any{"lease": lease}, http.StatusOK)
	if err := json.Unmarshal(raw, &result); err != nil || result.Status != proto.CallUnknown || result.CancelSent == nil || !*result.CancelSent {
		t.Fatalf("reconnected cancel=%s err=%v", raw, err)
	}
	for {
		frame := peer.readFrame(t, "reconnected cancel")
		if frame.Type == proto.WSCallCancel {
			if frame.DispatchID != offline.DispatchID || frame.LeaseID != offline.LeaseID {
				t.Fatalf("wrong cancel: %+v", frame)
			}
			break
		}
	}
	peer.send(t, proto.WSMessage{Type: "call_result", DispatchID: offline.DispatchID, Status: proto.CallFailed, Error: "CANCELED"})
	for {
		if msg := peer.readFrame(t, "canceled result ack"); msg.Type == "call_result_ack" {
			break
		}
	}
	callStatusIs(t, h, agent, "offline", proto.CallFailed)
	raw = h.do(t, agent, http.MethodGet, "/v1/calls/offline", nil, http.StatusOK)
	if err := json.Unmarshal(raw, &result); err != nil || result.Error != "CANCELED" {
		t.Fatalf("canceled result=%s err=%v", raw, err)
	}
}
