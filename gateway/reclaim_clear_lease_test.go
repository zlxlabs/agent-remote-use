package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// readRawFrame 读取网关下发的原始帧字节：lease_ended 的线上形状（是否出现、
// 值是否为 true）按 producer 实际发出的 payload 断言，不只断言解码后的结构体。
func (f *fakeNodeConn) readRawFrame(t *testing.T, desc string) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, payload, err := f.conn.Read(ctx)
	if err != nil {
		t.Fatalf("%s: no frame from gateway: %v", desc, err)
	}
	return payload
}

// clear-dispatch-one-lease-per-frame：admin device clear 的目标按租约分组下发，
// 每组一条 reclaim_clear、各自 ReclaimID；已结束租约（released_at 非空）的组带
// lease_ended=true，活跃租约组与无租约组不带——节点只在显式声明下补完回收
// （终止归属进程、删租约目录），归属判定在网关，不让节点凭本地状态猜。
// 恢复「取第一个非空 LeaseID 代表全批」的旧构造或删掉分组循环会红。
func TestClearDispatchGroupsTargetsByLease(t *testing.T) {
	h := startGateway(t)
	token := h.addDevice(t, "mac1")
	node := dialFakeNode(t, h, "mac1", token, map[string]string{"echo": "echo", "browser:webbridge:work": "webbridge"})
	agent := h.createAgent(t, "mac1:echo", "mac1:browser:webbridge:work")

	// 租约 A：持有 browser:webbridge:work，真实走一遍申请→归还（released_at 落库，已结束）。
	leaseA := leaseIDFrom(t, acquireBody(t, h, agent, map[string]any{
		"device": "mac1", "resource": "browser:webbridge:work", "ttl_seconds": 300, "holder": "browser-holder",
	}, http.StatusOK))
	node.readFrame(t, "lease A grant")
	// 租约 B：持有 echo，保持活跃（部分归还语义：租约仍有活跃资源）。
	leaseB := leaseIDFrom(t, acquireBody(t, h, agent, map[string]any{
		"device": "mac1", "resource": "echo", "ttl_seconds": 300,
	}, http.StatusOK))
	node.readFrame(t, "lease B grant")

	// A held browser can report a disconnected extension without changing the
	// lease or blocking its holder's calls. The gateway displays both facts.
	resource := "browser:webbridge:work"
	const disconnected = "webbridge-extension-disconnected: WebBridge extension is not connected"
	if err := h.g.applyResourceReadiness("mac1", "boot_inflight", []proto.ResourceReadiness{{Resource: resource, Ready: false, Reason: disconnected, Seq: 1}}); err != nil {
		t.Fatal(err)
	}
	status := h.do(t, h.admin, "GET", "/v1/status", nil, http.StatusOK)
	row := statusResourceJSON(t, status, "mac1", resource)
	if row["state"] != lease.StateToolUnavail || row["reason"] != disconnected || row["lease_id"] != leaseRawID(leaseA) || row["holder_label"] != "browser-holder" {
		t.Fatalf("held disconnected status=%v", row)
	}
	rawCall := h.do(t, agent, "POST", "/v1/calls", map[string]any{
		"call_id": "c_held_offline", "lease_id": leaseA, "resource": resource, "tool": "screenshot", "params": json.RawMessage(`{}`), "wait": false,
	}, http.StatusOK)
	var call callResponse
	if err := json.Unmarshal(rawCall, &call); err != nil || call.Status != proto.CallRunning {
		t.Fatalf("held call=%s err=%v", rawCall, err)
	}
	var dispatched proto.WSMessage
	for dispatched.Type != "call" {
		dispatched = node.readFrame(t, "held call dispatch")
	}
	if dispatched.CallID != "c_held_offline" || dispatched.LeaseID != leaseRawID(leaseA) || dispatched.Resource != resource {
		t.Fatalf("held call dispatch=%+v", dispatched)
	}
	node.send(t, proto.WSMessage{Type: "call_result", DispatchID: dispatched.DispatchID, Status: proto.CallSucceeded, Result: json.RawMessage(`{"ok":true}`)})
	for msg := node.readFrame(t, "call result acknowledgment"); msg.Type != "call_result_ack"; msg = node.readFrame(t, "call result acknowledgment") {
	}
	if err := h.g.applyResourceReadiness("mac1", "boot_inflight", []proto.ResourceReadiness{{Resource: resource, Ready: true, Seq: 2}}); err != nil {
		t.Fatal(err)
	}
	status = h.do(t, h.admin, "GET", "/v1/status", nil, http.StatusOK)
	row = statusResourceJSON(t, status, "mac1", resource)
	if row["state"] != statusStateHeld || row["lease_id"] != leaseRawID(leaseA) {
		t.Fatalf("reconnected held status=%v", row)
	}
	if err := h.g.applyResourceReadiness("mac1", "boot_inflight", []proto.ResourceReadiness{{Resource: resource, Ready: false, Reason: disconnected, Seq: 3}}); err != nil {
		t.Fatal(err)
	}

	h.do(t, agent, "POST", "/v1/leases/release", map[string]string{"lease_id": leaseA}, http.StatusOK)
	node.readFrame(t, "lease A release lease_update")
	reclaim := node.readFrame(t, "lease A reclaim")
	if reclaim.Type != proto.WSReclaim || reclaim.LeaseID != leaseRawID(leaseA) {
		t.Fatalf("reclaim frame=%+v want reclaim for %s", reclaim, leaseA)
	}
	node.send(t, proto.WSMessage{
		Type: proto.WSReclaimResult, Op: proto.ReclaimRelease, LeaseID: leaseRawID(leaseA),
		Device: "mac1", Status: proto.ReclaimOK, ReclaimID: reclaim.ReclaimID,
	})
	waitResourceClean(t, h, "mac1", "browser:webbridge:work")
	// 登记解除是 clear 可下发的闸：等它撤销，避免与状态写库竞态误判在飞。
	waitFor(t, "lease A reclaim registration released", func() bool {
		h.g.mu.Lock()
		defer h.g.mu.Unlock()
		_, busy := h.g.reclaimInFlight["mac1"]["browser:webbridge:work"]
		return !busy
	})

	// 三个隔离资源：
	//   browser:webbridge:work —— 最近持有者租约 A（已结束）→ lease_ended=true；
	//   echo         —— 最近持有者租约 B（活跃）→ lease_ended 缺省（false）；
	//   desktop      —— 无任何租约持有过 → 无租约组，LeaseID 为空、不删目录。
	for _, rc := range []string{"browser:webbridge:work", "desktop:agent-desktop", "echo"} {
		if err := h.g.setResourceState("mac1", rc, lease.StateQuarantined); err != nil {
			t.Fatal(err)
		}
	}

	raw := h.do(t, h.admin, "POST", "/v1/admin/devices/clear", map[string]any{"name": "mac1"}, http.StatusOK)
	var out struct {
		Pending []struct {
			Device    string   `json:"device"`
			Resources []string `json:"resources"`
		} `json:"pending"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err, string(raw))
	}
	if len(out.Pending) != 1 || !slices.Equal(out.Pending[0].Resources, []string{"browser:webbridge:work", "desktop:agent-desktop", "echo"}) {
		t.Fatalf("clear pending=%+v, want one entry listing all three resources (%s)", out.Pending, raw)
	}

	rawFrames := map[string][]byte{}
	frames := map[string]proto.WSMessage{}
	for i := 0; i < 3; i++ {
		payload := node.readRawFrame(t, "clear frame")
		var msg proto.WSMessage
		if err := json.Unmarshal(payload, &msg); err != nil {
			t.Fatal(err, string(payload))
		}
		if msg.Type != proto.WSReclaimClear || msg.Op != "clear" {
			t.Fatalf("frame %d: type=%s op=%s, want reclaim_clear/clear: %s", i, msg.Type, msg.Op, payload)
		}
		if _, dup := frames[msg.LeaseID]; dup {
			t.Fatalf("frame %d repeats lease group %q: %s", i, msg.LeaseID, payload)
		}
		rawFrames[msg.LeaseID] = payload
		frames[msg.LeaseID] = msg
	}
	if len(frames) != 3 {
		t.Fatalf("targets must split into 3 lease groups, got %d: %v", len(frames), rawFrames)
	}

	a, aok := frames[leaseRawID(leaseA)]
	b, bok := frames[leaseRawID(leaseB)]
	none, nok := frames[""]
	if !aok || !bok || !nok {
		t.Fatalf("frames must cover lease A (%s), lease B (%s) and the no-lease group: %v", leaseRawID(leaseA), leaseRawID(leaseB), rawFrames)
	}
	if !slices.Equal(a.Resources, []string{"browser:webbridge:work"}) {
		t.Fatalf("ended-lease group resources=%v, want [browser:webbridge:work] only: %s", a.Resources, rawFrames[leaseRawID(leaseA)])
	}
	if !a.LeaseEnded || !bytes.Contains(rawFrames[leaseRawID(leaseA)], []byte(`"lease_ended":true`)) {
		t.Fatalf("released lease must be dispatched with lease_ended=true, got %s", rawFrames[leaseRawID(leaseA)])
	}
	if !slices.Equal(b.Resources, []string{"echo"}) {
		t.Fatalf("active-lease group resources=%v, want [echo] only: %s", b.Resources, rawFrames[leaseRawID(leaseB)])
	}
	if b.LeaseEnded || bytes.Contains(rawFrames[leaseRawID(leaseB)], []byte(`"lease_ended":true`)) {
		t.Fatalf("active lease must not carry lease_ended=true, got %s", rawFrames[leaseRawID(leaseB)])
	}
	if !slices.Equal(none.Resources, []string{"desktop:agent-desktop"}) {
		t.Fatalf("no-lease group resources=%v, want [desktop]: %s", none.Resources, rawFrames[""])
	}
	if none.LeaseEnded || bytes.Contains(rawFrames[""], []byte(`"lease_ended":true`)) {
		t.Fatalf("no-lease group must not carry lease_ended=true, got %s", rawFrames[""])
	}
	// 每组各自的操作身份：ReclaimID 非空且不得跨组复用。
	ids := map[string]bool{}
	for lid, f := range frames {
		if f.ReclaimID == "" {
			t.Fatalf("frame for lease %q lacks reclaim_id: %s", lid, rawFrames[lid])
		}
		if ids[f.ReclaimID] {
			t.Fatalf("reclaim_id %s reused across lease groups", f.ReclaimID)
		}
		ids[f.ReclaimID] = true
	}

	// 各组回执互不影响：先回活跃组，再回已结束组，三个资源全部放回。
	for _, lid := range []string{leaseB, leaseA, ""} {
		f := frames[leaseRawID(lid)]
		node.send(t, proto.WSMessage{
			Type: proto.WSReclaimResult, Op: "clear", LeaseID: leaseRawID(lid), Device: "mac1",
			Resources: f.Resources, Status: proto.ReclaimOK, ReclaimID: f.ReclaimID,
		})
	}
	for _, rc := range []string{"browser:webbridge:work", "desktop:agent-desktop", "echo"} {
		waitResourceClean(t, h, "mac1", rc)
	}
}
