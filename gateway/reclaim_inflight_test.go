package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// fakeNodeConn 是直连网关 WS 的假节点：真实协议帧往返，断言网关实际发出的帧。
type fakeNodeConn struct {
	conn *websocket.Conn
}

func dialFakeNode(t *testing.T, h *harness, device, token string, adapters map[string]string) *fakeNodeConn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	header := http.Header{"Authorization": []string{"Bearer " + token}}
	conn, _, err := websocket.Dial(ctx, "ws://"+h.url[len("http://"):]+"/v1/node/ws", &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "") })
	hello, err := json.Marshal(proto.WSMessage{
		Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: device,
		BootID: "boot_inflight", ResourceAdapters: adapters,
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
	if err := json.Unmarshal(data, &reply); err != nil || reply.Type != "hello_ok" {
		t.Fatalf("hello reply=%s decode=%v, want hello_ok", data, err)
	}
	return &fakeNodeConn{conn: conn}
}

func (f *fakeNodeConn) send(t *testing.T, msg proto.WSMessage) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	b, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.conn.Write(ctx, websocket.MessageText, b); err != nil {
		t.Fatal(err)
	}
}

func (f *fakeNodeConn) readFrame(t *testing.T, desc string) proto.WSMessage {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, payload, err := f.conn.Read(ctx)
	if err != nil {
		t.Fatalf("%s: no frame from gateway: %v", desc, err)
	}
	var msg proto.WSMessage
	if err := json.Unmarshal(payload, &msg); err != nil {
		t.Fatalf("%s: decode frame %s: %v", desc, payload, err)
	}
	return msg
}

// expectSilence 断言屏障同步点之后网关不再发帧：回收/重验在飞时，状态上报
// 不得触发新的 reclaim_clear 下发。
func (f *fakeNodeConn) expectSilence(t *testing.T, desc string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	_, payload, err := f.conn.Read(ctx)
	if err == nil {
		t.Fatalf("%s: want no frame, got %s", desc, payload)
	}
}

// sendStatusBarrier 用 readLoop 的串行处理做同步：屏障状态落到 devices 表时，
// 先前的帧（含其触发的下发写帧）都已处理完，不靠 sleep。
func (f *fakeNodeConn) sendStatusBarrier(t *testing.T, h *harness, device string) {
	t.Helper()
	f.send(t, proto.WSMessage{Type: proto.WSDeviceStatus, Status: proto.DeviceLocked, Reason: "barrier"})
	waitStatus(t, h, h.admin, device, proto.DeviceLocked)
}

// setupReleaseInFlight 建立归还回收已下发、未回结果的现场。走真机事故路径：
// 部分归还（req.Resource 非空）不置 reclaim_pending，pendingReclaimLeases
// 排除拦不住后续重验。
func setupReleaseInFlight(t *testing.T, h *harness, token string) (agent, leaseID string, node *fakeNodeConn) {
	t.Helper()
	node = dialFakeNode(t, h, "mac1", token, map[string]string{"browser:work": "webbridge"})
	agent = h.createAgent(t, "mac1:browser:work")
	leaseID = leaseIDFrom(t, acquireBody(t, h, agent, map[string]any{
		"device": "mac1", "resource": "browser:work", "ttl_seconds": 300,
	}, http.StatusOK))
	grant := node.readFrame(t, "acquire lease_update")
	if grant.Type != proto.WSLeaseUpdate || grant.Op != "grant" {
		t.Fatalf("first frame=%+v want grant lease_update", grant)
	}
	h.do(t, agent, "POST", "/v1/leases/release", map[string]string{
		"lease_id": leaseID, "resource": "browser:work",
	}, http.StatusOK)
	grantRel := node.readFrame(t, "partial release lease_update")
	if grantRel.Type != proto.WSLeaseUpdate || grantRel.Op != "grant" {
		t.Fatalf("second frame=%+v want grant lease_update, got %+v", grantRel, grantRel)
	}
	reclaim := node.readFrame(t, "partial release reclaim")
	if reclaim.Type != proto.WSReclaim || reclaim.LeaseID != leaseID ||
		!slices.Equal(reclaim.Resources, []string{"browser:work"}) {
		t.Fatalf("third frame=%+v want reclaim [browser:work] for %s", reclaim, leaseID)
	}
	return agent, leaseID, node
}

// advanceToRevalidateInFlight 推进到重验已下发、结果未回：归还回收回
// draining 结果（设备级失败），设备恢复后重验的 reclaim_clear 已被节点读走。
func advanceToRevalidateInFlight(t *testing.T, h *harness, token string) (agent, leaseID string, node *fakeNodeConn) {
	t.Helper()
	agent, leaseID, node = setupReleaseInFlight(t, h, token)
	node.send(t, proto.WSMessage{
		Type: proto.WSReclaimResult, Op: proto.ReclaimRelease, LeaseID: leaseID,
		Device: "mac1", Resources: []string{"browser:work"},
		Status: proto.ReclaimDraining, Error: "health check: locked",
	})
	waitFor(t, "reclaim draining result applied", func() bool {
		var pending any
		if err := h.g.db.QueryRow(`SELECT reclaim_pending_at FROM leases WHERE id = ?`, leaseID).Scan(&pending); err != nil {
			return false
		}
		return pending == nil
	})
	assertResourceState(t, h, "mac1", "browser:work", lease.StateDraining)
	node.send(t, proto.WSMessage{Type: proto.WSDeviceStatus, Status: proto.DeviceOnline})
	clear := node.readFrame(t, "revalidate dispatch")
	if clear.Type != proto.WSReclaimClear || clear.Op != proto.ReclaimRevalidate ||
		!slices.Equal(clear.Resources, []string{"browser:work"}) {
		t.Fatalf("revalidate dispatch=%+v want reclaim_clear revalidate [browser:work]", clear)
	}
	return agent, leaseID, node
}

func assertResourceState(t *testing.T, h *harness, device, resource, want string) {
	t.Helper()
	var state string
	err := h.g.db.QueryRow(`SELECT state FROM resource_states WHERE device = ? AND resource = ?`, device, resource).Scan(&state)
	if err != nil {
		t.Fatalf("resource %s/%s state lookup: %v", device, resource, err)
	}
	if state != want {
		t.Fatalf("resource %s/%s state=%q want %q", device, resource, state, want)
	}
}

// sentinelDrainingResource 插入一个不相关 draining 浏览器资源作哨兵：设备状态
// 上报触发的重验帧必须恰好只含哨兵、不含在飞资源，正向断言替代负读（负读
// 超时会关闭 coder/websocket 连接，后续无法继续用同一条连接）。
func sentinelDrainingResource(t *testing.T, h *harness, resource string) {
	t.Helper()
	if _, err := h.g.db.Exec(`INSERT INTO resource_states(device, resource, state, updated_at) VALUES ('mac1', ?, 'draining', 0)`, resource); err != nil {
		t.Fatal(err)
	}
}

// assertRevalidateSkipsInFlight 断言重验帧恰好只含哨兵资源。
func assertRevalidateSkipsInFlight(t *testing.T, node *fakeNodeConn, sentinel string) {
	t.Helper()
	clear := node.readFrame(t, "revalidate dispatch after status report")
	if clear.Type != proto.WSReclaimClear || clear.Op != proto.ReclaimRevalidate ||
		!slices.Equal(clear.Resources, []string{sentinel}) {
		t.Fatalf("revalidate dispatch=%+v want reclaim_clear revalidate [%s] only (in-flight resource must be skipped)", clear, sentinel)
	}
}

// 回收或重验已下发、未收到终态期间，设备状态上报与管理员 clear 不得把资源
// 当成设备故障停住的 draining 放回：真机互斥被打破（归还后立即重新申请的
// 新实例被仍在跑的旧回收杀掉）正是这个缺口。
func TestReclaimInFlightBlocksPrematureRelease(t *testing.T) {
	t.Run("status reports skip in-flight reclaim", func(t *testing.T) { // (a)
		h := startGateway(t)
		token := h.addDevice(t, "mac1")
		_, _, node := setupReleaseInFlight(t, h, token)
		for _, st := range []struct {
			status      string
			desktopOnly bool
			sentinel    string
		}{
			{proto.DeviceToolUnavailable, true, "browser:work2"},
			{proto.DeviceOnline, false, "browser:work3"},
		} {
			sentinelDrainingResource(t, h, st.sentinel)
			node.send(t, proto.WSMessage{Type: proto.WSDeviceStatus, Status: st.status, Reason: "probe", DesktopOnly: st.desktopOnly})
			node.sendStatusBarrier(t, h, "mac1")
			assertRevalidateSkipsInFlight(t, node, st.sentinel)
		}
		assertResourceState(t, h, "mac1", "browser:work", lease.StateDraining)
	})

	t.Run("ok result restores availability", func(t *testing.T) { // (b)
		h := startGateway(t)
		token := h.addDevice(t, "mac1")
		agent, leaseID, node := setupReleaseInFlight(t, h, token)
		// 全量回执不携带资源列表：按租约解除全部在飞登记。
		node.send(t, proto.WSMessage{
			Type: proto.WSReclaimResult, Op: proto.ReclaimRelease, LeaseID: leaseID,
			Device: "mac1", Status: proto.ReclaimOK,
		})
		waitResourceClean(t, h, "mac1", "browser:work")
		leaseIDFrom(t, acquireBody(t, h, agent, map[string]any{
			"device": "mac1", "resource": "browser:work", "ttl_seconds": 300,
		}, http.StatusOK))
	})

	t.Run("draining result revalidates on recover", func(t *testing.T) { // (c)
		h := startGateway(t)
		token := h.addDevice(t, "mac1")
		_, _, node := advanceToRevalidateInFlight(t, h, token)
		node.expectSilence(t, "exactly one revalidate dispatch")
		assertResourceState(t, h, "mac1", "browser:work", lease.StateDraining)
	})

	t.Run("revalidate in flight dispatches once", func(t *testing.T) { // (d)
		h := startGateway(t)
		token := h.addDevice(t, "mac1")
		_, _, node := advanceToRevalidateInFlight(t, h, token)
		for _, st := range []struct {
			status      string
			desktopOnly bool
			sentinel    string
		}{
			{proto.DeviceToolUnavailable, true, "browser:work2"},
			{proto.DeviceOnline, false, "browser:work3"},
		} {
			sentinelDrainingResource(t, h, st.sentinel)
			node.send(t, proto.WSMessage{Type: proto.WSDeviceStatus, Status: st.status, Reason: "probe", DesktopOnly: st.desktopOnly})
			node.sendStatusBarrier(t, h, "mac1")
			assertRevalidateSkipsInFlight(t, node, st.sentinel)
		}
		assertResourceState(t, h, "mac1", "browser:work", lease.StateDraining)
	})

	t.Run("reconnect clears registry and revalidates", func(t *testing.T) { // (e)
		h := startGateway(t)
		token := h.addDevice(t, "mac1")
		_, _, node := advanceToRevalidateInFlight(t, h, token)
		_ = node.conn.Close(websocket.StatusGoingAway, "test")
		waitStatus(t, h, h.admin, "mac1", proto.DeviceOffline)
		node2 := dialFakeNode(t, h, "mac1", token, map[string]string{"browser:work": "webbridge"})
		node2.send(t, proto.WSMessage{Type: proto.WSDeviceStatus, Status: proto.DeviceOnline})
		var clear proto.WSMessage
		for {
			clear = node2.readFrame(t, "after reconnect")
			if clear.Type == proto.WSLeaseUpdate {
				continue // hello 时推送的活跃租约 grant
			}
			break
		}
		if clear.Type != proto.WSReclaimClear || clear.Op != proto.ReclaimRevalidate ||
			!slices.Equal(clear.Resources, []string{"browser:work"}) {
			t.Fatalf("after reconnect dispatch=%+v want reclaim_clear revalidate [browser:work]", clear)
		}
	})

	t.Run("device clear skips reclaim in progress", func(t *testing.T) { // (f)
		h := startGateway(t)
		token := h.addDevice(t, "mac1")
		_, _, _ = setupReleaseInFlight(t, h, token)
		raw := h.do(t, h.admin, "POST", "/v1/admin/devices/clear", map[string]any{"name": "mac1"}, http.StatusOK)
		var out struct {
			Skipped []map[string]any `json:"skipped"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		found := false
		for _, s := range out.Skipped {
			if s["device"] != "mac1" || s["reason"] != "reclaim in progress" {
				continue
			}
			res, ok := s["resources"].([]any)
			if !ok || len(res) != 1 || res[0] != "browser:work" {
				t.Fatalf("skipped entry resources=%v want [browser:work]", s["resources"])
			}
			found = true
		}
		if !found {
			t.Fatalf("device clear skipped=%v want reclaim-in-progress entry for browser:work", out.Skipped)
		}
	})
}
