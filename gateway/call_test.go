package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/adapter/echo"
	echodecl "github.com/zlxlabs/agent-remote-use/adapter/echo/decl"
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

	raw := h.do(t, agent, "POST", "/v1/leases", map[string]string{"holder": "t", "device": "mac1", "resource": "echo"}, http.StatusOK)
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
	h.g.mu.Lock()
	sess := h.g.conns["mac1"]
	h.g.mu.Unlock()
	watched := make(chan string, 4)
	// wsSession 字段必须持锁写：watch() 在 s.mu 内读 watched。
	sess.mu.Lock()
	sess.watched = watched
	sess.mu.Unlock()
	var o1, o2 struct {
		ID string `json:"lease"`
	}
	_ = json.Unmarshal(h.do(t, a1, "POST", "/v1/leases", map[string]string{"holder": "t", "device": "mac1", "resource": "echo"}, 200), &o1)
	_ = json.Unmarshal(h.do(t, a2, "POST", "/v1/leases", map[string]string{"holder": "t", "device": "mac1", "resource": "echo2"}, 200), &o2)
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
	_ = json.Unmarshal(h.do(t, agent, "POST", "/v1/leases", map[string]any{"holder": "t", "device": "mac1", "resources": []string{"desktop:agent-desktop", "exec"}}, 200), &l)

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
