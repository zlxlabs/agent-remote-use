package gateway

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestQueuedDisabledDeviceWaitsUntilEnabled(t *testing.T) {
	h := startGateway(t)
	nodeToken := h.addDevice(t, "mac1")
	node := dialFakeNode(t, h, "mac1", nodeToken, map[string]string{"echo": "echo"})
	owner := h.createAgent(t, "mac1:echo")
	waiter := h.createAgent(t, "mac1:echo")
	leaseID := leaseIDFrom(t, acquireBody(t, h, owner, map[string]any{"device": "mac1", "resource": "echo"}, http.StatusOK))
	node.readFrame(t, "owner grant")
	done := make(chan []byte, 1)
	go func() {
		done <- postAcquire(t, h.url, waiter, map[string]any{"device": "mac1", "resource": "echo", "wait_seconds": 20})
	}()
	waitForQueueLen(t, h, "mac1", 1)
	h.do(t, h.admin, "POST", "/v1/admin/devices/disable", map[string]string{"name": "mac1"}, http.StatusOK)
	// 与节点握手后相同的队列推进入口，确定在禁用后运行。
	h.g.mu.Lock()
	entry := h.g.queue[0]
	_, reason := h.g.tryGrantLocked(h.g.clock.Now(), entry)
	_, err := h.g.pumpLocked(h.g.clock.Now(), "mac1")
	queued := len(h.g.queue)
	h.g.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if !proto.Is(reason, proto.BUSY) || !strings.Contains(reason.Error(), "queued-device-disabled") || queued != 1 {
		t.Fatalf("disabled queue reason=%v queue=%d, want BUSY queued-device-disabled and one waiter", reason, queued)
	}
	select {
	case result := <-done:
		t.Fatalf("disabled waiter returned early: %s", result)
	default:
	}
	// 通过真实 WebSocket 重新握手，覆盖节点恢复链路。
	dialFakeNode(t, h, "mac1", nodeToken, map[string]string{"echo": "echo"})
	// 模拟禁用期间占用解除，启用路由必须推进并授予排队请求。
	if _, err := h.g.db.Exec(`UPDATE lease_resources SET released_at = ? WHERE lease_id = ? AND released_at IS NULL`, h.g.clock.Now().Unix(), leaseRawID(leaseID)); err != nil {
		t.Fatal(err)
	}
	h.do(t, h.admin, "POST", "/v1/admin/devices/enable", map[string]string{"name": "mac1"}, http.StatusOK)
	select {
	case result := <-done:
		if got := leaseIDFrom(t, result); got == "" || got == leaseID {
			t.Fatalf("expected new lease, got %s", result)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("enable did not grant queued waiter")
	}

	t.Run("timeout", func(t *testing.T) {
		timeoutWaiter := h.createAgent(t, "mac1:echo")
		done := make(chan []byte, 1)
		go func() {
			done <- postAcquire(t, h.url, timeoutWaiter, map[string]any{"device": "mac1", "resource": "echo", "wait_seconds": 2})
		}()
		waitForQueueLen(t, h, "mac1", 1)
		h.do(t, h.admin, "POST", "/v1/admin/devices/disable", map[string]string{"name": "mac1"}, http.StatusOK)
		h.g.mu.Lock()
		_, err := h.g.pumpLocked(h.g.clock.Now(), "mac1")
		h.g.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		select {
		case result := <-done:
			if errCode(t, result) != proto.BUSY || !strings.Contains(string(result), "queue timeout") {
				t.Fatalf("disabled waiter timeout=%s, want BUSY queue timeout", result)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("disabled waiter did not time out")
		}
	})

	t.Run("other candidate and deleted device", func(t *testing.T) {
		h := startGateway(t)
		h.addDevice(t, "mac1")
		h.addDevice(t, "mac2")
		h.declareResources(t, "mac2", "echo")
		setOnline(t, h, "mac2")
		agent := h.createAgent(t, "mac1:echo", "mac2:echo")
		id, err := h.g.lookupToken(agent)
		if err != nil {
			t.Fatal(err)
		}
		h.do(t, h.admin, "POST", "/v1/admin/devices/disable", map[string]string{"name": "mac1"}, http.StatusOK)
		entry := &queueEntry{leaseID: mustLeaseID(t), devices: []string{"mac1", "mac2"}, tokenID: id.tokenID, wants: []string{"echo"}, ttl: time.Minute, ch: make(chan queueResult, 1)}
		h.g.mu.Lock()
		h.g.enqueueLocked(entry)
		_, err = h.g.pumpLocked(h.g.clock.Now(), "mac1")
		h.g.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		if result := <-entry.ch; result.err != nil || result.l == nil || result.l.Device != "mac2" {
			t.Fatalf("candidate result=%+v, want mac2 lease", result)
		}
		entry = &queueEntry{leaseID: mustLeaseID(t), device: "mac1", tokenID: id.tokenID, wants: []string{"echo"}, ttl: time.Minute, ch: make(chan queueResult, 1)}
		h.g.mu.Lock()
		h.g.enqueueLocked(entry)
		h.g.mu.Unlock()
		h.do(t, h.admin, "POST", "/v1/admin/devices/remove", map[string]string{"name": "mac1"}, http.StatusOK)
		h.g.mu.Lock()
		_, err = h.g.pumpLocked(h.g.clock.Now(), "mac1")
		h.g.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		select {
		case result := <-entry.ch:
			if !proto.Is(result.err, proto.NO_MATCH) {
				t.Fatalf("deleted device result=%+v, want NO_MATCH", result)
			}
		default:
			t.Fatal("deleted device left waiter queued")
		}
	})
}

func TestImmediateAcquireCannotDelayEarlierConflictingRequest(t *testing.T) {
	h := startGateway(t)
	h.addDevice(t, "mac1")
	h.declareResources(t, "mac1", "echo", "exec")
	setOnline(t, h, "mac1")
	owner := h.createAgent(t, "mac1:echo")
	waiting := h.createAgent(t, "mac1:echo", "mac1:exec")
	newcomer := h.createAgent(t, "mac1:exec")
	acquireBody(t, h, owner, map[string]any{"device": "mac1", "resource": "echo"}, http.StatusOK)
	id, err := h.g.lookupToken(waiting)
	if err != nil {
		t.Fatal(err)
	}
	waitingID := mustLeaseID(t)
	h.g.mu.Lock()
	h.g.enqueueLocked(&queueEntry{leaseID: waitingID, device: "mac1", tokenID: id.tokenID, wants: []string{"echo", "exec"}, ttl: time.Minute, ch: make(chan queueResult, 1)})
	h.g.mu.Unlock()
	body := acquireBody(t, h, newcomer, map[string]any{"device": "mac1", "resource": "exec"}, http.StatusConflict)
	if got := errCode(t, body); got != proto.BUSY {
		t.Fatalf("acquire error=%s, want BUSY", got)
	}
}
