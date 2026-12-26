package gateway

import (
	"net/http"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestQueuedRequestRejectsDisabledDeviceInsteadOfWaiting(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	h.addDevice(t, "mac1")
	h.declareResources(t, "mac1", "echo")
	setOnline(t, h, "mac1")
	id, err := h.g.lookupToken(h.createAgent(t, "mac1:echo"))
	if err != nil {
		t.Fatal(err)
	}
	entry := &queueEntry{leaseID: mustLeaseID(t), device: "mac1", tokenID: id.tokenID, wants: []string{"echo"}, ttl: time.Minute, ch: make(chan queueResult, 1)}
	h.g.mu.Lock()
	h.g.enqueueLocked(entry)
	h.g.mu.Unlock()
	if err := h.g.setDeviceStatus("mac1", proto.DeviceDisabled, "1", "boot_test"); err != nil {
		t.Fatal(err)
	}
	h.g.mu.Lock()
	_, err = h.g.pumpLocked(h.g.clock.Now(), "mac1")
	h.g.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-entry.ch:
		if !proto.Is(result.err, proto.DEVICE_UNAVAILABLE) {
			t.Fatalf("queue result=%+v, want DEVICE_UNAVAILABLE", result)
		}
	default:
		t.Fatal("disabled device kept a queued request waiting")
	}
}

func TestImmediateAcquireCannotDelayEarlierConflictingRequest(t *testing.T) {
	t.Parallel()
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
