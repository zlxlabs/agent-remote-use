package gateway

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func dialReadinessBoot(t *testing.T, h *harness, token string, hello proto.WSMessage) (*fakeNodeConn, proto.WSMessage) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws://"+strings.TrimPrefix(h.url, "http://")+"/v1/node/ws", &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + token}},
	})
	if err != nil {
		t.Fatal(err)
	}
	peer := &fakeNodeConn{conn: conn}
	frames := startFramePump(t, peer)
	if err := conn.Write(ctx, websocket.MessageText, encodeTestHello(t, h.g, hello)); err != nil {
		t.Fatal(err)
	}
	reply := frames.readFrame(t, "hello_ok")
	if reply.Type != "hello_ok" {
		t.Fatalf("frame=%+v, want hello_ok", reply)
	}
	return peer, reply
}

func TestReclaimUnreadyBlocksDesktopUntilNewBootReadyWS(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	token := h.addDevice(t, "mac1")
	desktop := lease.ResourceDesktop
	adapters := map[string]string{desktop: "desktop", "exec": "exec", "echo": "echo"}
	old := dialFakeNode(t, h, "mac1", token, adapters)
	a := h.createAgent(t, "mac1:"+desktop, "mac1:exec")
	id := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{
		"device": "mac1", "resources": []string{desktop, "exec"},
	}, http.StatusOK))
	if grant := old.readFrame(t, "initial grant"); grant.Type != proto.WSLeaseUpdate || grant.Op != "grant" {
		t.Fatalf("frame=%+v, want lease grant", grant)
	}
	h.do(t, a, "POST", "/v1/leases/release", map[string]string{"lease_id": id}, http.StatusOK)
	if release := old.readFrame(t, "release"); release.Type != proto.WSLeaseUpdate || release.Op != "release" {
		t.Fatalf("frame=%+v, want lease release", release)
	}
	reclaim := old.readFrame(t, "mixed reclaim")
	if reclaim.Type != proto.WSReclaim || reclaim.ReclaimID == "" || reclaim.LeaseID != leaseRawID(id) ||
		!slices.Contains(reclaim.LeaseResources, desktop) || !slices.Contains(reclaim.LeaseResources, "exec") {
		t.Fatalf("frame=%+v, want desktop/exec reclaim", reclaim)
	}

	// 回收回执在网关异步落库；桌面排队在 draining 时保留，提交
	// tool_unavailable 后才收到 DEVICE_UNAVAILABLE，不产生第二份租约。
	waiter, err := h.g.lookupToken(a)
	if err != nil {
		t.Fatal(err)
	}
	queued := make(chan queueResult, 1)
	queuedLeaseID := mustLeaseID(t)
	h.g.mu.Lock()
	h.g.enqueueLocked(&queueEntry{
		leaseID: queuedLeaseID, devices: []string{"mac1"}, tokenID: waiter.tokenID, wants: []string{desktop},
		ttl: time.Minute, deadline: h.g.clock.Now().Add(time.Minute), ch: queued,
	})
	h.g.mu.Unlock()
	old.send(t, proto.WSMessage{
		Type: proto.WSReclaimResult, Op: reclaim.Reason, Device: "mac1", LeaseID: reclaim.LeaseID,
		ReclaimID: reclaim.ReclaimID, BootID: "boot_inflight", Status: proto.ReclaimOK,
		Error: "health check: screen locked", FailedResources: []string{desktop},
		ResourceVerdicts: []proto.ResourceVerdict{
			{Resource: desktop, Clean: proto.CleanProven, FailedStep: proto.ReclaimStepHealth, Reason: "health check: screen locked", Seq: 50},
			{Resource: "exec", Clean: proto.CleanProven, Ready: true, Seq: 50},
		},
	})
	select {
	case result := <-queued:
		if result.l != nil || !proto.Is(result.err, proto.DEVICE_UNAVAILABLE) {
			t.Fatalf("queued desktop received lease=%v error=%v, want DEVICE_UNAVAILABLE", result.l != nil, result.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("queued desktop did not receive the reclaim outcome")
	}
	assertResourceState(t, h, "mac1", desktop, lease.StateToolUnavail)
	if err := old.conn.Close(websocket.StatusNormalClosure, "restart"); err != nil {
		t.Fatal(err)
	}

	peer, hello := dialReadinessBoot(t, h, token, proto.WSMessage{
		Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: "mac1", BootID: "boot_new",
		ResourceAdapters: adapters, InflightDispatchIDs: []string{},
	})
	request := map[string]any{"device": "mac1", "resource": desktop, "holder": "t"}
	// 必须在首个设备状态帧之前测，避免被锁屏设备闸挡住而假绿。
	if raw := acquireBody(t, h, a, request, http.StatusServiceUnavailable); errCode(t, raw) != proto.DEVICE_UNAVAILABLE {
		t.Fatalf("blocked acquire response=%s, want DEVICE_UNAVAILABLE", raw)
	}
	assertResourceState(t, h, "mac1", desktop, lease.StateToolUnavail)
	if len(hello.ResourceReadiness) != 1 || hello.ResourceReadiness[0] != (proto.ResourceReadiness{Resource: desktop}) {
		t.Fatalf("hello_ok readiness=%+v, want only unready desktop", hello.ResourceReadiness)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for _, resource := range []string{"echo", desktop} {
		peer.send(t, proto.WSMessage{
			Type: proto.WSDeviceStatus, Status: proto.DeviceOnline, BootID: "boot_new",
			ResourceReadiness: []proto.ResourceReadiness{{Resource: resource, Ready: true, Seq: 1}},
		})
		// 网关读完状态帧才读下一个 Ping 并回 Pong。
		if err := peer.conn.Ping(ctx); err != nil {
			t.Fatal(err)
		}
		if resource != desktop {
			assertResourceState(t, h, "mac1", desktop, lease.StateToolUnavail)
		}
	}
	if state, _, _ := readResourceRow(t, h, "mac1", desktop); state != lease.StateAvailable {
		t.Fatalf("desktop state=%q after ready, want available", state)
	}
	// 复用 request 会撞已注入的 lease_id（#494），第二次申请用新 body。
	leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resource": desktop, "holder": "t"}, http.StatusOK))
}

func TestReadyDeleteFailureClosesSessionAndReissuesHint(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	token := h.addDevice(t, "mac1")
	adapters := map[string]string{"echo": "echo"}
	peer := dialFakeNode(t, h, "mac1", token, adapters)
	// 同代 boot 行也要重新提示，否则失败后重连仍会漏掉它。
	if err := h.g.writeToolUnavailable("mac1", "echo", "health failed"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.db.Exec(`CREATE TRIGGER fail_ready_delete BEFORE DELETE ON resource_readiness
		WHEN OLD.device = 'mac1' AND OLD.resource = 'echo'
		BEGIN SELECT RAISE(ABORT, 'test readiness delete failure'); END`); err != nil {
		t.Fatal(err)
	}
	ready := proto.WSMessage{
		Type: proto.WSDeviceStatus, Status: proto.DeviceOnline, BootID: "boot_inflight",
		ResourceReadiness: []proto.ResourceReadiness{{Resource: "echo", Ready: true, Seq: 1}},
	}
	peer.send(t, ready)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, _, err := peer.conn.Read(ctx); websocket.CloseStatus(err) != websocket.StatusInternalError {
		t.Fatalf("ready deletion failure did not close the node with 1011: %v", err)
	}
	assertResourceState(t, h, "mac1", "echo", lease.StateToolUnavail)
	if _, err := h.g.db.Exec(`DROP TRIGGER fail_ready_delete`); err != nil {
		t.Fatal(err)
	}
	peer, reply := dialReadinessBoot(t, h, token, proto.WSMessage{
		Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: "mac1", BootID: "boot_inflight",
		ResourceAdapters: adapters, InflightDispatchIDs: []string{},
	})
	if !slices.Equal(reply.ResourceReadiness, []proto.ResourceReadiness{{Resource: "echo"}}) {
		t.Fatalf("reconnect hello_ok=%+v, want still-unavailable echo hint", reply)
	}
	ready.ResourceReadiness[0].Seq++
	peer.send(t, ready)
	if err := peer.conn.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := h.g.db.QueryRow(`SELECT count(*) FROM resource_readiness WHERE device = 'mac1' AND resource = 'echo'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("echo rows after fresh proof: count=%d err=%v", count, err)
	}
}
