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
	peer.send(t, hello)
	reply := frames.readFrame(t, "hello_ok")
	if reply.Type != "hello_ok" {
		t.Fatalf("frame=%+v, want hello_ok", reply)
	}
	return peer, reply
}

func TestReclaimUnreadyBlocksDesktopUntilNewBootReadyWS(t *testing.T) {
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

	// 回收回执在网关异步落库；exec 的排队授予帧是提交后的屏障。
	waiter, err := h.g.lookupToken(h.createAgent(t, "mac1:exec"))
	if err != nil {
		t.Fatal(err)
	}
	h.g.mu.Lock()
	h.g.enqueueLocked(&queueEntry{
		devices: []string{"mac1"}, tokenID: waiter.tokenID, wants: []string{"exec"},
		ttl: time.Minute, deadline: h.g.clock.Now().Add(time.Minute), ch: make(chan queueResult, 1),
	})
	h.g.mu.Unlock()
	old.send(t, proto.WSMessage{
		Type: proto.WSReclaimResult, Op: reclaim.Reason, Device: "mac1", LeaseID: reclaim.LeaseID,
		ReclaimID: reclaim.ReclaimID, BootID: "boot_inflight", Status: proto.ReclaimOK,
		ResourceVerdicts: []proto.ResourceVerdict{
			{Resource: desktop, Clean: proto.CleanProven, FailedStep: proto.ReclaimStepHealth, Reason: "screen locked", Seq: 50},
			{Resource: "exec", Clean: proto.CleanProven, Ready: true, Seq: 50},
		},
	})
	if grant := old.readFrame(t, "exec grant after reclaim"); grant.Type != proto.WSLeaseUpdate || grant.Op != "grant" ||
		grant.Lease == nil || !slices.Contains(grant.Lease.Resources, "exec") {
		t.Fatalf("frame=%+v, want queued exec grant", grant)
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
	if raw := h.do(t, a, "POST", "/v1/leases", request, http.StatusServiceUnavailable); errCode(t, raw) != proto.DEVICE_UNAVAILABLE {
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
	leaseIDFrom(t, h.do(t, a, "POST", "/v1/leases", request, http.StatusOK))
}
