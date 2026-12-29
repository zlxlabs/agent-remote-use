package gateway

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestSweepExpiredSkipsRunningCallUntilItSettles(t *testing.T) {
	clock := newStepClock()
	h := startGatewayClock(t, clock)
	h.g.stopSweeper()
	dialFakeNode(t, h, "mac1", h.addDevice(t, "mac1"), map[string]string{"echo": "echo"})
	agent := h.createAgent(t, "mac1:echo")
	handle := leaseIDFrom(t, acquireBody(t, h, agent, map[string]any{"device": "mac1", "resource": "echo"}, http.StatusOK))
	id, err := h.g.lookupToken(agent)
	if err != nil {
		t.Fatal(err)
	}
	// A persisted RUNNING row can outlive the in-memory execution timer after restart.
	const dispatchID = "d_sweep_running"
	if err := h.g.insertCall(callRow{TokenID: id.tokenID, CallID: "sweep-running", DispatchID: dispatchID,
		LeaseID: leaseRawID(handle), Device: "mac1", Resource: "echo", Tool: "echo", Params: "{}", Status: proto.CallRunning}); err != nil {
		t.Fatal(err)
	}
	clock.Add(lease.DefaultTTL + time.Second)
	sweep := func() []*lease.Lease {
		t.Helper()
		h.g.mu.Lock()
		defer h.g.mu.Unlock()
		marked, err := h.g.sweepExpired(clock.Now())
		if err != nil {
			t.Fatal(err)
		}
		return marked
	}
	if marked := sweep(); len(marked) != 0 {
		t.Fatalf("swept expired lease with a RUNNING call: %+v", marked)
	}
	if accepted, updated, err := h.g.persistCallResult("mac1", proto.WSMessage{DispatchID: dispatchID,
		Status: proto.CallSucceeded, Result: json.RawMessage(`{"ok":true}`)}); err != nil || !accepted || !updated {
		t.Fatalf("settle call: accepted=%t updated=%t err=%v", accepted, updated, err)
	}
	if marked := sweep(); len(marked) != 1 || marked[0].ID != leaseRawID(handle) || marked[0].ReclaimPendingAt == nil {
		t.Fatalf("settled call must no longer protect expired lease: %+v", marked)
	}
}
