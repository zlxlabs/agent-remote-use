package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	echodecl "github.com/zlxlabs/agent-remote-use/adapter/echo/decl"
	"github.com/zlxlabs/agent-remote-use/node"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// encodeReconcileHello mirrors the wire bytes recorded from the real node in
// node/result_outbox_test.go; the consumer fixture does not use WSMessage to
// encode the required field, so an accidental JSON tag rename cannot self-pass.
func encodeReconcileHello(boot string, ids ...string) []byte {
	if ids == nil {
		ids = []string{}
	}
	body, _ := json.Marshal(ids)
	return fmt.Appendf(nil, `{"type":"hello","protocol_version":%q,"device":"mac1","boot_id":%q,"inflight_dispatch_ids":%s,"resource_adapters":{"echo":"echo"},"adapter_digests":{"echo":%q}}`, proto.ProtocolVersion, boot, body, proto.DeclDigest(echodecl.Declaration))
}

func dialReconcilePeer(t *testing.T, h *harness, token string, hello []byte) *fakeNodeConn {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(h.url, "http")+"/v1/node/ws", &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + token}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	if err := conn.Write(ctx, websocket.MessageText, hello); err != nil {
		t.Fatal(err)
	}
	return &fakeNodeConn{conn: conn}
}

func callStatusIs(t *testing.T, h *harness, agent, callID, want string) {
	t.Helper()
	var got callResponse
	if err := json.Unmarshal(h.do(t, agent, http.MethodGet, "/v1/calls/"+callID, nil, http.StatusOK), &got); err != nil {
		t.Fatal(err)
	}
	if got.Status != want || (want == proto.LOST && got.Error != proto.LOST) {
		t.Fatalf("call %s status=%s error=%q, want status=%s", callID, got.Status, got.Error, want)
	}
}

func TestHelloReconcilesAsyncCallsWithinAndAcrossBoots(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, boot string
		keep       bool
	}{
		{"same_boot_absent", "boot_original", false},
		{"same_boot_present", "boot_original", true},
		{"new_boot_absent", "boot_replacement", false},
		{"new_boot_present", "boot_replacement", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := startGateway(t)
			token := h.addDevice(t, "mac1")
			agent := h.createAgent(t, "mac1:echo")
			old := dialReconcilePeer(t, h, token, encodeReconcileHello("boot_original"))
			if msg := old.readFrame(t, "original hello"); msg.Type != "hello_ok" {
				t.Fatalf("initial hello reply=%+v", msg)
			}
			lease := leaseIDFrom(t, acquireBody(t, h, agent, map[string]any{"device": "mac1", "resource": "echo"}, http.StatusOK))
			const id = "c_async"
			raw := h.do(t, agent, http.MethodPost, "/v1/calls", map[string]any{
				"call_id": id, "lease_id": lease, "resource": "echo", "tool": "echo", "params": json.RawMessage(`{}`), "wait": false,
			}, http.StatusOK)
			var started callResponse
			if err := json.Unmarshal(raw, &started); err != nil || started.Status != proto.CallRunning {
				t.Fatalf("async dispatch=%s decode=%v", raw, err)
			}
			var dispatched proto.WSMessage
			for dispatched.Type != "call" {
				dispatched = old.readFrame(t, "initial dispatch")
			}
			if dispatched.CallID != id || dispatched.DispatchID == "" {
				t.Fatalf("dispatch=%+v", dispatched)
			}
			if err := old.conn.CloseNow(); err != nil {
				t.Fatal(err)
			}

			hello := encodeReconcileHello(tc.boot)
			want := proto.LOST
			if tc.keep {
				hello = encodeReconcileHello(tc.boot, dispatched.DispatchID)
				want = proto.CallRunning
			}
			peer := dialReconcilePeer(t, h, token, hello)
			if msg := peer.readFrame(t, "reconnect hello"); msg.Type != "hello_ok" {
				t.Fatalf("reconnect reply=%+v", msg)
			}
			callStatusIs(t, h, agent, id, want)
			if tc.keep {
				peer.send(t, proto.WSMessage{Type: "call_result", DispatchID: dispatched.DispatchID, Status: proto.CallSucceeded, Result: json.RawMessage(`{"ok":true}`)})
				for {
					msg := peer.readFrame(t, "confirmed result")
					if msg.Type == "call_result_ack" && msg.DispatchID == dispatched.DispatchID {
						break
					}
				}
				callStatusIs(t, h, agent, id, proto.CallSucceeded)
			}
		})
	}
}

func TestHelloSettlesPersistedButUndispatchedCallAfterGatewayRestart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	admin, err := Init(dir)
	if err != nil {
		t.Fatal(err)
	}
	first := startGatewayAt(t, dir)
	first.admin = admin
	token := first.addDevice(t, "mac1")
	agent := first.createAgent(t, "mac1:echo")
	old := dialReconcilePeer(t, first, token, encodeReconcileHello("boot_original"))
	if msg := old.readFrame(t, "pre-crash hello"); msg.Type != "hello_ok" {
		t.Fatalf("initial hello reply=%+v", msg)
	}
	lease := leaseIDFrom(t, acquireBody(t, first, agent, map[string]any{"device": "mac1", "resource": "echo"}, http.StatusOK))
	id, err := first.g.lookupToken(agent)
	if err != nil {
		t.Fatal(err)
	}
	const call, dispatch = "c_pre_dispatch", "d_pre_dispatch"
	row := callRow{
		TokenID: id.tokenID, CallID: call, DispatchID: dispatch, LeaseID: leaseRawID(lease), Device: "mac1",
		Resource: "echo", Tool: "echo", Params: "{}", Status: proto.CallRunning,
		ParamsHash: callFingerprint(first.g.auditSecretKey(), leaseRawID(lease), "echo", "echo", []byte(`{}`)),
	}
	// 模拟网关只提交了生产 insertCall，从未开始 WS 写入。
	if err := first.g.insertCall(row); err != nil {
		t.Fatal(err)
	}
	if err := old.conn.CloseNow(); err != nil {
		t.Fatal(err)
	}
	closeGateway(t, first)

	h := startGatewayAt(t, dir)
	callStatusIs(t, h, agent, call, proto.CallRunning) // 启动本身不能推断调用丢失。
	peer := dialReconcilePeer(t, h, token, encodeReconcileHello("boot_original"))
	if msg := peer.readFrame(t, "post-restart hello"); msg.Type != "hello_ok" {
		t.Fatalf("reconnect reply=%+v", msg)
	}
	callStatusIs(t, h, agent, call, proto.LOST)
	var replay callResponse
	if err := json.Unmarshal(h.do(t, agent, http.MethodPost, "/v1/calls", map[string]any{
		"call_id": call, "lease_id": lease, "resource": "echo", "tool": "echo", "params": json.RawMessage(`{}`), "wait": false,
	}, http.StatusOK), &replay); err != nil || replay.Status != proto.LOST || replay.Error != proto.LOST {
		t.Fatalf("replay=%+v decode=%v, want LOST", replay, err)
	}
	// 回放 HTTP 已结束才发送结果探针；其 ack 前必能看到任何重派帧。
	peer.send(t, proto.WSMessage{Type: "call_result", DispatchID: dispatch, Status: proto.CallSucceeded})
	for {
		msg := peer.readFrame(t, "replay fence")
		if msg.Type == "call" {
			t.Fatalf("replayed call was dispatched: %+v", msg)
		}
		if msg.Type == "call_result_ack" && msg.DispatchID == dispatch {
			break
		}
	}
	callStatusIs(t, h, agent, call, proto.LOST)
}

func TestV6HelloRequiresInflightArray(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	token := h.addDevice(t, "mac1")
	prefix := fmt.Sprintf(`{"type":"hello","protocol_version":%q,"device":"mac1","boot_id":"boot","adapter_digests":{}`, proto.ProtocolVersion)
	for _, suffix := range []string{`}`, `,"inflight_dispatch_ids":null}`, `,"inflight_dispatch_ids":[null]}`} {
		peer := dialReconcilePeer(t, h, token, []byte(prefix+suffix))
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		_, raw, err := peer.conn.Read(ctx)
		cancel()
		if websocket.CloseStatus(err) != websocket.StatusPolicyViolation || !strings.Contains(err.Error(), "inflight") && !strings.Contains(err.Error(), "dispatch ID") {
			t.Fatalf("invalid hello %s got %s / %v, want policy violation", suffix, raw, err)
		}
	}
}

func TestReconnectReplaysLargePartialToOriginalHTTPWaiter(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	token := h.addDevice(t, "mac1")
	agent := h.createAgent(t, "mac1:echo")
	h.g.mu.Lock()
	h.g.storageLimit = 1 // 真实结果上传经过网关，由额度闸产生 STORAGE_FULL。
	h.g.mu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	// 只拦截第一次 call_result，模拟帧未到网关即断线；hello 和重放帧
	// 完整转发，直接断言真实节点发送的字节而不是手造 PARTIAL 结果。
	var connections atomic.Int32
	hellos, results := make(chan []byte, 4), make(chan []byte, 4)
	mux := http.NewServeMux()
	mux.Handle("/", h.g.Handler())
	mux.HandleFunc("GET /v1/node/ws", func(w http.ResponseWriter, r *http.Request) {
		upstream, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(h.url, "http")+r.URL.Path, &websocket.DialOptions{HTTPHeader: http.Header{
			"Authorization": {r.Header.Get("Authorization")},
		}})
		if err != nil {
			t.Error(err)
			return
		}
		defer upstream.CloseNow()
		peer, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer peer.CloseNow()
		index := connections.Add(1)
		peer.SetReadLimit(proto.MaxWSMessage)
		upstream.SetReadLimit(proto.MaxWSMessage)
		go func() {
			defer peer.CloseNow()
			for {
				typ, raw, err := upstream.Read(ctx)
				if err != nil || peer.Write(ctx, typ, raw) != nil {
					return
				}
			}
		}()
		for {
			typ, raw, err := peer.Read(ctx)
			if err != nil {
				return
			}
			var msg proto.WSMessage
			if err := json.Unmarshal(raw, &msg); err != nil {
				t.Error(err)
				return
			}
			switch msg.Type {
			case "hello":
				hellos <- raw
			case "call_result":
				results <- raw
				if index == 1 {
					return
				}
			}
			if err := upstream.Write(ctx, typ, raw); err != nil {
				return
			}
		}
	})
	proxy := httptest.NewServer(mux)
	defer proxy.Close()
	const reason = "PARTIAL: result not retained (STORAGE_FULL)"
	body := `{"data":"` + strings.Repeat("x", proto.ResultFileThreshold) + `"}`
	connected := make(chan struct{}, 2)
	n, err := node.New(node.Config{GatewayURL: proxy.URL, Token: token, Device: "mac1", DataDir: t.TempDir(), Connected: connected,
		Adapters: map[string]node.Invoker{"echo": &fakeUpstream{out: []byte(body)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- n.Run(ctx) }()
	defer func() { cancel(); <-done }()
	select {
	case <-connected:
	case <-ctx.Done():
		t.Fatal("node did not complete initial hello")
	}
	take := func(ch <-chan []byte, desc string) []byte {
		t.Helper()
		select {
		case b := <-ch:
			return b
		case <-ctx.Done():
			t.Fatalf("missing %s", desc)
			return nil
		}
	}
	decodeHello := func(desc string) (string, string) {
		t.Helper()
		var snapshot struct {
			Boot string          `json:"boot_id"`
			IDs  json.RawMessage `json:"inflight_dispatch_ids"`
		}
		if err := json.Unmarshal(take(hellos, desc), &snapshot); err != nil {
			t.Fatal(err)
		}
		return snapshot.Boot, string(snapshot.IDs)
	}
	boot, initialIDs := decodeHello("initial hello")
	if boot == "" || initialIDs != "[]" {
		t.Fatalf("initial hello boot=%q inflight_dispatch_ids=%q", boot, initialIDs)
	}
	lease := leaseIDFrom(t, acquireBody(t, h, agent, map[string]any{"device": "mac1", "resource": "echo"}, http.StatusOK))
	const id = "c_partial_reconnected"
	response := make(chan []byte, 1)
	go func() {
		response <- postCall(t, h.url, agent, map[string]any{"call_id": id, "lease_id": lease, "resource": "echo", "tool": "echo", "params": json.RawMessage(`{}`)})
	}()
	first := take(results, "first result frame")
	var reported proto.WSMessage
	if err := json.Unmarshal(first, &reported); err != nil || reported.Status != proto.PARTIAL || reported.DispatchID == "" || string(reported.Result) != body {
		t.Fatalf("first result status=%q dispatch=%q body bytes=%d decode=%v", reported.Status, reported.DispatchID, len(reported.Result), err)
	}
	newBoot, snapshot := decodeHello("reconnect hello")
	if newBoot != boot || snapshot != fmt.Sprintf(`[%q]`, reported.DispatchID) {
		t.Fatalf("reconnect hello boot=%q dispatch IDs=%s, want boot=%q and %q", newBoot, snapshot, boot, reported.DispatchID)
	}
	if replay := take(results, "outbox replay"); !bytes.Equal(first, replay) {
		t.Fatal("result replay differs from the dropped frame")
	}
	var ret callResponse
	if err := json.Unmarshal(take(response, "original HTTP response"), &ret); err != nil || ret.Status != proto.PARTIAL || ret.Error != reason || string(ret.Result) != body {
		t.Fatalf("waiting response status=%q reason=%q body bytes=%d decode=%v", ret.Status, ret.Error, len(ret.Result), err)
	}
	var queried callResponse
	if err := json.Unmarshal(h.do(t, agent, http.MethodGet, "/v1/calls/"+id, nil, http.StatusOK), &queried); err != nil || queried.Status != proto.PARTIAL || queried.Error != reason || len(queried.Result) != 0 {
		t.Fatalf("stored response status=%q reason=%q body bytes=%d decode=%v", queried.Status, queried.Error, len(queried.Result), err)
	}
}
