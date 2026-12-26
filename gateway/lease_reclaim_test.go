package gateway

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestQuarantinedMutexContinuation(t *testing.T) {
	h := startGateway(t)
	h.addDevice(t, "mac1")
	setOnline(t, h, "mac1")
	h.declareResources(t, "mac1", "desktop:agent-desktop", "browser:webbridge:work", "browser:webbridge:personal")
	a := h.createAgent(t, "mac1:desktop:agent-desktop", "mac1:browser:webbridge:work", "mac1:browser:webbridge:personal")
	// 桌面隔离（反例 26）：浏览器申请立即 DEVICE_UNAVAILABLE，不排队。
	if _, err := h.g.db.Exec(`INSERT INTO resource_states(device, resource, state, updated_at) VALUES ('mac1', 'desktop:agent-desktop', 'quarantined', 0)`); err != nil {
		t.Fatal(err)
	}
	raw := acquireBody(t, h, a, map[string]any{"holder": "t", "device": "mac1", "resources": []string{"browser:webbridge:work"}}, http.StatusServiceUnavailable)
	if code := errCode(t, raw); code != proto.DEVICE_UNAVAILABLE {
		t.Fatalf("desktop quarantined -> browser want DEVICE_UNAVAILABLE got %s (%s)", code, raw)
	}
	// 桌面本身也不可授。
	raw = acquireBody(t, h, a, map[string]any{"holder": "t", "device": "mac1", "resources": []string{"desktop:agent-desktop"}}, http.StatusServiceUnavailable)
	if code := errCode(t, raw); code != proto.DEVICE_UNAVAILABLE {
		t.Fatalf("quarantined resource want DEVICE_UNAVAILABLE got %s (%s)", code, raw)
	}
	// 桌面隔离时不授任何浏览器（设计：桌面不干净，旧进程可能还在操作整个会话）。
	raw = acquireBody(t, h, a, map[string]any{"holder": "t", "device": "mac1", "resources": []string{"browser:webbridge:personal"}}, http.StatusServiceUnavailable)
	if code := errCode(t, raw); code != proto.DEVICE_UNAVAILABLE {
		t.Fatalf("desktop quarantined -> sibling browser also blocked want DEVICE_UNAVAILABLE got %s (%s)", code, raw)
	}

	// 浏览器隔离时桌面申请被拒，兄弟 profile 不受影响（在另一台设备上验证，
	// mac1 的桌面仍处于第一段的隔离状态）。
	h.addDevice(t, "mac2")
	setOnline(t, h, "mac2")
	h.declareResources(t, "mac2", "desktop:agent-desktop", "browser:webbridge:work", "browser:webbridge:personal")
	c := h.createAgent(t, "mac2:desktop:agent-desktop", "mac2:browser:webbridge:work", "mac2:browser:webbridge:personal")
	if _, err := h.g.db.Exec(`INSERT INTO resource_states(device, resource, state, updated_at) VALUES ('mac2', 'browser:webbridge:work', 'draining', 0)`); err != nil {
		t.Fatal(err)
	}
	raw = acquireBody(t, h, c, map[string]any{"holder": "t", "device": "mac2", "resources": []string{"desktop:agent-desktop"}}, http.StatusConflict)
	if code := errCode(t, raw); code != proto.BUSY {
		t.Fatalf("browser draining -> desktop want BUSY (queueable) got %s (%s)", code, raw)
	}
	acquireBody(t, h, c, map[string]any{"device": "mac2", "resources": []string{"browser:webbridge:personal"}}, http.StatusOK)
}

// PR#6 收口：调用即续期只在确认节点在线、调用真正下发时落库；
// 节点离线返回 DEVICE_UNAVAILABLE 的调用不续期（到期时间不变）。
func TestOfflineCallDoesNotRenewLease(t *testing.T) {
	clock := newStepClock()
	h := startGatewayClock(t, clock)
	stopNode := startNode(t, h, "mac1")
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOnline)
	a := h.createAgent(t, "mac1:echo")
	l := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resource": "echo", "ttl_seconds": 120}, http.StatusOK))
	expires := func() int64 {
		t.Helper()
		var v int64
		if err := h.g.db.QueryRow(`SELECT expires_at FROM leases WHERE id = ?`, leaseRawID(l)).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	before := expires()
	// 跨秒推进：expires_at 是秒级 Unix 时间，同秒内前后相等会让断言失效。
	clock.Add(2 * time.Second)
	stopNode()
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOffline)
	raw := h.do(t, a, "POST", "/v1/calls", map[string]any{
		"call_id": "c_offline", "lease_id": l, "resource": "echo", "tool": "echo", "params": json.RawMessage(`{}`),
	}, http.StatusServiceUnavailable)
	if code := errCode(t, raw); code != proto.DEVICE_UNAVAILABLE {
		t.Fatalf("offline call want DEVICE_UNAVAILABLE got %s (%s)", code, raw)
	}
	if after := expires(); after != before {
		t.Fatalf("offline call renewed lease: before=%d after=%d", before, after)
	}
}

func TestOfflineRenewDeniedAndReleasePending(t *testing.T) {
	h := startGateway(t)
	stopNode := startNode(t, h, "mac1")
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOnline)
	a := h.createAgent(t, "mac1:echo")
	l := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resource": "echo"}, http.StatusOK))

	// 反例 6（网关部分）：断连期间续期被拒绝 DEVICE_UNAVAILABLE。
	// 停掉节点进程，避免它的自动重连把设备拉回 online。
	stopNode()
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOffline)
	raw := h.do(t, a, "POST", "/v1/leases/renew", map[string]any{"lease_id": l}, http.StatusServiceUnavailable)
	if code := errCode(t, raw); code != proto.DEVICE_UNAVAILABLE {
		t.Fatalf("offline renew want DEVICE_UNAVAILABLE got %s (%s)", code, raw)
	}
	// 离线归还：立即成功并标记待回收，互斥延续。
	raw = h.do(t, a, "POST", "/v1/leases/release", map[string]string{"lease_id": l}, http.StatusOK)
	if !bytes.Contains(raw, []byte(`"reclaim_pending":true`)) || !bytes.Contains(raw, []byte(lease.ReclaimOffline)) {
		t.Fatalf("offline release want pending reclaim, got %s", raw)
	}
	b := h.createAgent(t, "mac1:echo")
	// 设备重新在线后（节点未连回也无妨，租约互斥看网关侧占用）验证互斥延续。
	setOnline(t, h, "mac1")
	raw = acquireBody(t, h, b, map[string]any{"holder": "t", "device": "mac1", "resource": "echo"}, http.StatusConflict)
	if code := errCode(t, raw); code != proto.BUSY {
		t.Fatalf("pending-reclaim resource must stay occupied want BUSY got %s (%s)", code, raw)
	}
}

func TestSweeperMarksExpired(t *testing.T) {
	old := heartbeatInterval
	heartbeatInterval = 20 * time.Millisecond
	t.Cleanup(func() { heartbeatInterval = old })
	clock := newStepClock()
	h := startGatewayClock(t, clock)
	h.addDevice(t, "mac1")
	setOnline(t, h, "mac1")
	h.declareResources(t, "mac1", "echo")
	a := h.createAgent(t, "mac1:echo")
	l := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resource": "echo", "ttl_seconds": 1}, http.StatusOK))
	clock.Add(2 * time.Second)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var pending sql.NullInt64
		if err := h.g.db.QueryRow(`SELECT reclaim_pending_at FROM leases WHERE id = ?`, leaseRawID(l)).Scan(&pending); err != nil {
			t.Fatal(err)
		}
		if pending.Valid {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("sweeper never marked the expired lease")
}

// draining 期间 --wait 申请入队，回收完成后拿到租约（错误表：暂时被占 → BUSY；
// 反例 26 的 DEVICE_UNAVAILABLE 只针对 quarantined）。
func TestDrainingWaitQueuedUntilReclaimDone(t *testing.T) {
	h := startGateway(t)
	startNode(t, h, "mac1")
	a := h.createAgent(t, "mac1:echo")
	b := h.createAgent(t, "mac1:echo")
	l := leaseIDFrom(t, acquireBody(t, h, a, map[string]any{"device": "mac1", "resource": "echo", "ttl_seconds": 120}, http.StatusOK))
	h.do(t, a, "POST", "/v1/leases/release", map[string]string{"lease_id": l}, http.StatusOK)
	done := make(chan []byte, 1)
	go func() {
		done <- postAcquire(t, h.url, b, map[string]any{"device": "mac1", "resource": "echo", "wait_seconds": 10})
	}()
	select {
	case raw := <-done:
		if id := leaseIDFrom(t, raw); id == "" || id == l {
			t.Fatalf("queued acquire want fresh lease, got %s", raw)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("--wait acquire never granted after reclaim")
	}
}
