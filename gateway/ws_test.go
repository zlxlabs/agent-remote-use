package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/adapter/echo"
	echodecl "github.com/zlxlabs/agent-remote-use/adapter/echo/decl"
	execdecl "github.com/zlxlabs/agent-remote-use/adapter/exec/decl"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/node"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestProtocolVersionMismatch(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	header := http.Header{}
	header.Set("Authorization", "Bearer "+nodeTok)
	conn, _, err := websocket.Dial(ctx, "ws://"+h.url[len("http://"):]+"/v1/node/ws", &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	hello, err := json.Marshal(proto.WSMessage{
		Type: "hello", ProtocolVersion: "4", Device: "mac1", BootID: "boot_test",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageText, hello); err != nil {
		t.Fatal(err)
	}
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var reply proto.WSMessage
	if err := json.Unmarshal(data, &reply); err != nil {
		t.Fatal(err)
	}
	if reply.Type != "hello_reject" || reply.Reason != proto.DeviceVersionMismatch || reply.GatewayVersion != "5" || reply.NodeVersion != "4" {
		t.Fatalf("reply=%+v", reply)
	}
	waitStatus(t, h, h.admin, "mac1", proto.DeviceVersionMismatch)
}

// dialHello 用假节点令牌连接网关并完成 hello 握手，返回网关首条响应
// （hello_ok 或 hello_reject）。hello 经真实 JSON 序列化边界发送，可携带
// AdapterDigests（新节点）或省略该字段（旧节点）。
func dialHello(t *testing.T, h *harness, token string, hello proto.WSMessage) proto.WSMessage {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	header := http.Header{"Authorization": []string{"Bearer " + token}}
	conn, _, err := websocket.Dial(ctx, "ws://"+h.url[len("http://"):]+"/v1/node/ws", &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "") })
	b, err := json.Marshal(hello)
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageText, b); err != nil {
		t.Fatal(err)
	}
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var reply proto.WSMessage
	if err := json.Unmarshal(data, &reply); err != nil {
		t.Fatal(err)
	}
	return reply
}

func resourceStateOf(t *testing.T, h *harness, device, resource string) (string, string) {
	t.Helper()
	var state, reason string
	if err := h.g.db.QueryRow(
		`SELECT state, reason FROM (`+projectedResourceStates+`) WHERE device = ? AND resource = ?`,
		device, resource).Scan(&state, &reason); err != nil {
		t.Fatalf("resource_states %s/%s: %v", device, resource, err)
	}
	return state, reason
}

// TestWSHelloRejectsUnknownOrMismatchedResourcePerResource 锁死逐资源拒绝：
// 单个未知适配器或资源不匹配不再 hello_reject 拒掉整台设备（旧行为），设备
// 照常 online，坏资源不进授予映射并标 tool_unavailable 带明确原因。改回整
// 台拒绝、或拒绝资源不落 tool_unavailable 原因时本测试变红。
func TestWSHelloRejectsUnknownOrMismatchedResourcePerResource(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, resource, adapter, wantReason string
	}{
		{"unknown adapter", "browser:webbridge:work", "missing", `unknown adapter "missing"`},
		{"resource mismatch", "desktop:agent-desktop", "webbridge", `resource "desktop:agent-desktop" does not match adapter "webbridge"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := startGateway(t)
			nodeTok := h.addDevice(t, "mac1")
			reply := dialHello(t, h, nodeTok, proto.WSMessage{
				Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: "mac1", BootID: "boot_per_resource", InflightDispatchIDs: []string{},
				ResourceAdapters: map[string]string{tc.resource: tc.adapter},
			})
			if reply.Type != "hello_ok" {
				t.Fatalf("partial bad adapter must not reject device: reply=%+v", reply)
			}
			waitStatus(t, h, h.admin, "mac1", proto.DeviceOnline)
			h.g.mu.Lock()
			adapters := h.g.resourceAdapters["mac1"]
			h.g.mu.Unlock()
			if len(adapters) != 0 {
				t.Fatalf("rejected resource must not enter grant mapping: %v", adapters)
			}
			state, reason := resourceStateOf(t, h, "mac1", tc.resource)
			if state != lease.StateToolUnavail || !strings.Contains(reason, tc.wantReason) {
				t.Fatalf("resource_states[%s]=%s reason=%q, want %s with %q", tc.resource, state, reason, lease.StateToolUnavail, tc.wantReason)
			}
		})
	}
}

// TestWSHelloDigestMismatchRejectsSingleResource 锁死摘要漂移只拒单资源：
// echo 的摘要与网关内置声明不一致时该资源不进授予映射并标 tool_unavailable
// （原因含 digest mismatch），同设备 exec 走正确摘要照常可用。
func TestWSHelloDigestMismatchRejectsSingleResource(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	real := proto.DeclDigest(echodecl.Declaration)
	wrong := real
	if wrong[0] == 'f' {
		wrong = "0" + wrong[1:]
	} else {
		wrong = "f" + wrong[1:]
	}
	reply := dialHello(t, h, nodeTok, proto.WSMessage{
		Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: "mac1", BootID: "boot_digest", InflightDispatchIDs: []string{},
		ResourceAdapters: map[string]string{"echo": "echo", "exec": "exec"},
		AdapterDigests:   map[string]string{"echo": wrong, "exec": proto.DeclDigest(execdecl.Declaration)},
	})
	if reply.Type != "hello_ok" {
		t.Fatalf("digest drift must not reject device: reply=%+v", reply)
	}
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOnline)
	h.g.mu.Lock()
	adapters := h.g.resourceAdapters["mac1"]
	h.g.mu.Unlock()
	if adapters["echo"] != "" || adapters["exec"] != "exec" {
		t.Fatalf("grant mapping after digest drift: %v", adapters)
	}
	state, reason := resourceStateOf(t, h, "mac1", "echo")
	if state != lease.StateToolUnavail || !strings.Contains(reason, "digest mismatch") {
		t.Fatalf("resource_states[echo]=%s reason=%q, want tool_unavailable with digest mismatch", state, reason)
	}
}

// TestWSHelloWithoutDigestsBackwardCompatible 锁死向后兼容：旧节点 hello
// 不带 adapter_digests 字段时，合法资源照常写入授予映射、设备 online，
// 不因缺摘要被拒或标 tool_unavailable。新网关对旧节点加摘要硬要求时变红。
func TestWSHelloWithoutDigestsBackwardCompatible(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	reply := dialHello(t, h, nodeTok, proto.WSMessage{
		Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: "mac1", BootID: "boot_legacy", InflightDispatchIDs: []string{},
		ResourceAdapters: map[string]string{"echo": "echo"},
	})
	if reply.Type != "hello_ok" {
		t.Fatalf("legacy hello without digests must be accepted: reply=%+v", reply)
	}
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOnline)
	h.g.mu.Lock()
	adapter := h.g.resourceAdapters["mac1"]["echo"]
	h.g.mu.Unlock()
	if adapter != "echo" {
		t.Fatalf("legacy resource_adapters[echo]=%q, want echo", adapter)
	}
	var n int
	if err := h.g.db.QueryRow(`SELECT COUNT(1) FROM (`+projectedResourceStates+`) WHERE device = ? AND state = ?`, "mac1", lease.StateToolUnavail).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("legacy hello must not write tool_unavailable, got %d rows", n)
	}
}

// TestNodeHelloDigestsGrantEcho 端到端：真实节点 hello 携带声明摘要且与
// 网关内置声明一致，echo 照常获租。摘要键空间或比对改坏（节点摘要生成与
// 网关 DeclDigest 不一致）时 echo 被拒，本测试变红。
func TestNodeHelloDigestsGrantEcho(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	connected := make(chan struct{}, 8)
	n, err := node.New(node.Config{GatewayURL: h.url, Token: nodeTok, Device: "mac1",
		Adapters: map[string]node.Invoker{"echo": &echo.Adapter{}}, Connected: connected})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = n.Run(ctx) }()
	select {
	case <-connected:
	case <-time.After(10 * time.Second):
		t.Fatal("node did not connect")
	}
	ag := h.createAgent(t, "mac1:echo")
	raw := acquireBody(t, h, ag, map[string]any{"holder": "t", "device": "mac1", "resource": "echo"}, http.StatusOK)
	if !bytes.Contains(raw, []byte("lease_id")) {
		t.Fatalf("echo lease with matching digests: %s", raw)
	}
}

func TestWSMessageTooBig(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	header := http.Header{}
	header.Set("Authorization", "Bearer "+nodeTok)
	conn, _, err := websocket.Dial(ctx, "ws://"+h.url[len("http://"):]+"/v1/node/ws", &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	big := bytes.Repeat([]byte("a"), proto.MaxWSMessage+1)
	if err := conn.Write(ctx, websocket.MessageText, big); err != nil {
		t.Fatalf("write oversized: %v", err)
	}
	_, _, err = conn.Read(ctx)
	if err == nil {
		t.Fatal("expected read error after oversized message")
	}
	if !bytes.Contains([]byte(err.Error()), []byte("too")) && websocket.CloseStatus(err) != websocket.StatusMessageTooBig {
		t.Fatalf("want message too big, got %v (close=%v)", err, websocket.CloseStatus(err))
	}
}

func TestNodeReconnectAfterDisconnect(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	nodeIdentity, err := h.g.lookupToken(nodeTok)
	if err != nil {
		t.Fatal(err)
	}
	if nodeIdentity.kind != proto.KindNode {
		t.Fatalf("node token kind=%s", nodeIdentity.kind)
	}
	var resourceGrants int
	if err := h.g.db.QueryRow(`SELECT COUNT(1) FROM token_resources WHERE token_id = ?`, nodeIdentity.tokenID).Scan(&resourceGrants); err != nil {
		t.Fatal(err)
	}
	if resourceGrants != 0 {
		t.Fatalf("node token has agent resource grants: %d", resourceGrants)
	}
	connected := make(chan struct{}, 8)
	n, err := node.New(node.Config{GatewayURL: h.url, Token: nodeTok, Device: "mac1",
		Adapters: map[string]node.Invoker{"echo": &echo.Adapter{}}, Connected: connected})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = n.Run(ctx) }()
	select {
	case <-connected:
	case <-time.After(10 * time.Second):
		t.Fatal("first connect")
	}
	h.g.mu.Lock()
	resourceAdapter := h.g.resourceAdapters["mac1"]["echo"]
	h.g.mu.Unlock()
	if resourceAdapter != "echo" {
		t.Fatalf("node hello resource_adapters[echo]=%q, want declaration name echo", resourceAdapter)
	}
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOnline)
	h.g.Disconnect("mac1")
	select {
	case <-connected:
	case <-time.After(10 * time.Second):
		t.Fatal("reconnect did not happen")
	}
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOnline)
}

func TestWSConsumeFailureDoesNotPublishDeviceOnline(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	agentID, _ := createAgentID(t, h)
	pairingID, secret, _, err := h.g.createPairing(agentID, 600)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.g.redeemPairing(pairingID, secret, "sess", "pair-node", "linux", []string{"echo"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.approvePairing(pairingID, []string{"echo"}); err != nil {
		t.Fatal(err)
	}
	_, _, nodeToken, _, err := h.g.collectPairing(pairingID, "sess")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.db.Exec(`CREATE TRIGGER fail_pairing_consume BEFORE UPDATE OF state ON pairings
		WHEN NEW.state = 'consumed' BEGIN SELECT RAISE(ABORT, 'injected consume failure'); END`); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	header := http.Header{"Authorization": []string{"Bearer " + nodeToken}}
	conn, _, err := websocket.Dial(ctx, "ws://"+h.url[len("http://"):]+"/v1/node/ws", &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		t.Fatal(err)
	}
	hello, err := json.Marshal(proto.WSMessage{
		Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: "pair-node", BootID: "boot_pair", InflightDispatchIDs: []string{},
		ResourceAdapters: map[string]string{"echo": "echo"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageText, hello); err != nil {
		t.Fatal(err)
	}
	if _, _, err := conn.Read(ctx); err == nil || websocket.CloseStatus(err) != websocket.StatusInternalError {
		t.Fatalf("connection close after pairing consume failure: err=%v close=%d", err, websocket.CloseStatus(err))
	}
	_ = conn.Close(websocket.StatusNormalClosure, "")

	var status string
	if err := h.g.db.QueryRow(`SELECT status FROM devices WHERE name = ?`, "pair-node").Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status == proto.DeviceOnline {
		t.Fatalf("device remains online after consume failure: status=%s", status)
	}
}

func TestWSRejectsPairingTokenAfterCollectDeadline(t *testing.T) {
	t.Parallel()
	clock := newStepClock()
	h := startGatewayClock(t, clock)
	agentID, _ := createAgentID(t, h)
	pairingID, secret, _, err := h.g.createPairing(agentID, 600)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.g.redeemPairing(pairingID, secret, "sess", "late-node", "linux", []string{"echo"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.approvePairing(pairingID, []string{"echo"}); err != nil {
		t.Fatal(err)
	}
	_, _, nodeToken, _, err := h.g.collectPairing(pairingID, "sess")
	if err != nil || nodeToken == "" {
		t.Fatalf("collect before deadline: token=%q err=%v", nodeToken, err)
	}
	clock.Add(time.Duration(pairingApproveTTL+1) * time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	header := http.Header{"Authorization": []string{"Bearer " + nodeToken}}
	conn, _, err := websocket.Dial(ctx, "ws://"+h.url[len("http://"):]+"/v1/node/ws", &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		t.Fatal(err)
	}
	hello, err := json.Marshal(proto.WSMessage{
		Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: "late-node", BootID: "boot_late", InflightDispatchIDs: []string{},
		ResourceAdapters: map[string]string{"echo": "echo"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageText, hello); err != nil {
		t.Fatal(err)
	}
	if _, _, err := conn.Read(ctx); err == nil || websocket.CloseStatus(err) != websocket.StatusInternalError {
		t.Fatalf("late pairing handshake close: err=%v close=%d", err, websocket.CloseStatus(err))
	}
	_ = conn.Close(websocket.StatusNormalClosure, "")

	state, err := h.g.pairingState(pairingID)
	if err != nil || state != pairingExpired {
		t.Fatalf("pairing state=%s err=%v", state, err)
	}
	if _, err := h.g.lookupToken(nodeToken); !proto.Is(err, proto.UNAUTHORIZED) {
		t.Fatalf("expired node token authentication err=%v, want UNAUTHORIZED", err)
	}
	var status string
	if err := h.g.db.QueryRow(`SELECT status FROM devices WHERE name = ?`, "late-node").Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status == proto.DeviceOnline {
		t.Fatalf("device went online after collect deadline: status=%s", status)
	}
}

// The real node owns both connections and encodes both replies. The test
// captures those exact bytes and feeds the same gateway result consumer.
func TestReclaimResendBusyThenOriginalResultOnNewConnection(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	token := h.addDevice(t, "mac1")
	setOnline(t, h, "mac1")
	h.declareResources(t, "mac1", "echo")
	agent := h.createAgent(t, "mac1:echo")
	request := map[string]any{"device": "mac1", "resource": "echo"}
	handle := leaseIDFrom(t, acquireBody(t, h, agent, request, http.StatusOK))
	lid := leaseRawID(handle)
	h.do(t, agent, "POST", "/v1/leases/release", map[string]string{"lease_id": handle}, http.StatusOK)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	connections := make(chan *websocket.Conn)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		select {
		case connections <- conn:
		case <-ctx.Done():
			_ = conn.CloseNow()
		}
	}))
	defer server.Close()
	inv := &pauseReclaimCleanup{entered: make(chan struct{}), resume: make(chan struct{})}
	resume := sync.OnceFunc(func() { close(inv.resume) })
	defer resume()
	n, err := node.New(node.Config{GatewayURL: server.URL, Token: token, Device: "mac1", DataDir: t.TempDir(),
		Adapters: map[string]node.Invoker{"echo": inv}, Decls: []proto.AdapterDecl{echodecl.Declaration}})
	if err != nil {
		t.Fatal(err)
	}
	stopped := make(chan struct{})
	go func() { defer close(stopped); _ = n.Run(ctx) }()
	defer func() { cancel(); <-stopped }()
	send := func(conn *websocket.Conn, msg proto.WSMessage) {
		t.Helper()
		payload, err := json.Marshal(msg)
		if err != nil {
			t.Fatal(err)
		}
		if err := conn.Write(ctx, websocket.MessageText, payload); err != nil {
			t.Fatal(err)
		}
	}
	connect := func(gen int64) (*websocket.Conn, proto.WSMessage) {
		t.Helper()
		var conn *websocket.Conn
		select {
		case conn = <-connections:
		case <-ctx.Done():
			t.Fatal("node did not connect")
		}
		t.Cleanup(func() { _ = conn.CloseNow() })
		if hello := readWSMessage(t, conn); hello.Type != "hello" || hello.Device != "mac1" {
			t.Fatalf("node hello=%+v", hello)
		}
		send(conn, proto.WSMessage{Type: "hello_ok", ProtocolVersion: proto.ProtocolVersion})
		h.g.mu.Lock()
		delete(h.g.reclaimInFlight, "mac1") // same-boot session replacement
		cmd, err := h.g.prepareReclaimLocked("mac1", lid, &wsSession{gen: gen})
		h.g.mu.Unlock()
		if err != nil || cmd.Type != proto.WSReclaim || cmd.ReclaimID == "" {
			t.Fatalf("gateway reclaim command=%+v err=%v", cmd, err)
		}
		send(conn, cmd)
		return conn, cmd
	}
	first, original := connect(1)
	select {
	case <-inv.entered:
	case <-ctx.Done():
		t.Fatal("original reclaim did not enter cleanup")
	}
	_ = first.CloseNow()
	second, resent := connect(2)
	if original.ReclaimID == resent.ReclaimID {
		t.Fatal("resend did not change ReclaimID")
	}
	readResult := func() ([]byte, proto.WSMessage) {
		t.Helper()
		for {
			typ, raw, err := second.Read(ctx)
			if err != nil || typ != websocket.MessageText {
				t.Fatalf("node result frame type=%v err=%v", typ, err)
			}
			var msg proto.WSMessage
			if err := json.Unmarshal(raw, &msg); err != nil {
				t.Fatal(err)
			}
			if msg.Type == proto.WSReclaimResult {
				return raw, msg
			}
		}
	}
	raw, busy := readResult()
	var busyWire struct {
		ErrorCode string `json:"error_code"`
		Original  string `json:"previous_reclaim_id"`
	}
	if err := json.Unmarshal(raw, &busyWire); err != nil || busyWire.ErrorCode != proto.BUSY || busyWire.Original != original.ReclaimID || busy.ReclaimID != resent.ReclaimID {
		t.Fatalf("invalid resent BUSY frame: %s (%v)", raw, err)
	}
	h.g.applyReclaimResult(busy)
	assertResourceState(t, h, "mac1", "echo", lease.StateDraining)
	pending, err := h.g.getLease(lid)
	if err != nil || pending.ReclaimPendingAt == nil {
		t.Fatalf("BUSY cleared pending reclaim: %v, err=%v", pending, err)
	}
	h.g.mu.Lock()
	flight := h.g.reclaimInFlight["mac1"].resources["echo"]
	h.g.mu.Unlock()
	if flight == "" {
		t.Fatal("BUSY cleared in-flight reclaim")
	}
	resume()
	_, success := readResult()
	if success.ReclaimID != original.ReclaimID || success.Status != proto.ReclaimOK {
		t.Fatalf("expected original terminal success on the new connection, got %+v", success)
	}
	h.g.applyReclaimResult(success)
	if finished, err := h.g.getLease(lid); err != nil || finished.ReclaimPendingAt != nil {
		t.Fatalf("original result did not settle the lease: %v, err=%v", finished, err)
	}
	// 复用 request 会撞已注入的 lease_id（#494），第二次申请用新 body。
	acquireBody(t, h, agent, map[string]any{"device": "mac1", "resource": "echo", "holder": "t"}, http.StatusOK)
}

type pauseReclaimCleanup struct {
	echo.Adapter
	entered chan struct{}
	resume  chan struct{}
}

func (i *pauseReclaimCleanup) CleanupSession(string, string) error {
	close(i.entered)
	<-i.resume
	return nil
}
