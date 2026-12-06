package gateway

import (
	"net/http"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestResourceRecoveryGrantsQueuedHolderBeforeImmediateAcquire(t *testing.T) {
	for _, mode := range []string{"reclaim", "revalidate", "admin clear", "holder clear", "self heal"} {
		t.Run(mode, func(t *testing.T) {
			clock := &manualClock{t: time.Now().UTC()}
			h := startGatewayClock(t, clock)
			n := dialFakeNode(t, h, "mac1", h.addDevice(t, "mac1"), map[string]string{"echo": "echo"})
			owner, waiting, newcomer := h.createAgent(t, "mac1:echo"), h.createAgent(t, "mac1:echo"), h.createAgent(t, "mac1:echo")
			request := map[string]any{"device": "mac1", "resource": "echo"}
			handle := leaseIDFrom(t, acquireBody(t, h, owner, request, http.StatusOK))
			n.readFrame(t, "holder's grant")
			lid := leaseRawID(handle)
			id, err := h.g.lookupToken(waiting)
			if err != nil {
				t.Fatal(err)
			}
			// The waiter arrived while the original holder still had the resource.
			// Quarantine itself rejects new, rather than already queued, requests.
			entry := &queueEntry{leaseID: mustLeaseID(t), device: "mac1", tokenID: id.tokenID, wants: []string{"echo"}, ttl: time.Minute, ch: make(chan queueResult, 1)}
			h.g.mu.Lock()
			h.g.enqueueLocked(entry)
			h.g.mu.Unlock()
			var cmd proto.WSMessage
			switch mode {
			case "reclaim":
				h.do(t, owner, "POST", "/v1/leases/release", map[string]string{"lease_id": handle}, http.StatusOK)
				if msg := n.readFrame(t, "release"); msg.Type != proto.WSLeaseUpdate || msg.Op != "release" {
					t.Fatalf("release frame: %+v", msg)
				}
				cmd = n.readFrame(t, "reclaim")
			case "revalidate":
				markLeasePending(t, h, lid, proto.ReclaimRelease)
				if _, err := h.g.db.Exec(`INSERT INTO resource_states(device, resource, state, reason, lease_id, updated_at)
					VALUES ('mac1', 'echo', 'draining', ?, ?, 0)`, drainWaitingHealth, lid); err != nil {
					t.Fatal(err)
				}
				h.g.revalidateDraining("mac1")
				cmd = n.readFrame(t, "revalidate")
			default:
				markLeasePending(t, h, lid, proto.ReclaimRelease)
				reason := quarantineReclaimFailed
				if mode == "holder clear" {
					reason = proto.ReclaimExpired
				}
				bootID := ""
				if mode == "self heal" {
					bootID = "boot_inflight" // dialFakeNode 的握手启动代。
				}
				if err := h.g.persistQuarantine(h.g.db, "mac1", "echo", reason, lid, inflightQuarantineDetail, bootID, false); err != nil {
					t.Fatal(err)
				}
				if mode == "self heal" {
					h.g.applyReclaimHeal("mac1", proto.WSMessage{
						Type: proto.WSReclaimHealed, LeaseID: lid, Device: "mac1", BootID: bootID,
						Resources: []string{"echo"}, OriginalReason: inflightQuarantineDetail, ReturnedDispatchIDs: &[]string{},
					})
					var originalReason string
					if err := h.g.db.QueryRow(`SELECT original_reason FROM reclaim_self_heal_audit WHERE lease_id = ? AND resource = 'echo'`, lid).Scan(&originalReason); err != nil || originalReason != quarantineReclaimFailed+": "+inflightQuarantineDetail {
						t.Fatalf("self-heal audit reason=%q err=%v", originalReason, err)
					}
				} else {
					if mode == "admin clear" {
						h.do(t, h.admin, "POST", "/v1/admin/devices/clear", map[string]string{"name": "mac1"}, http.StatusOK)
					} else {
						h.do(t, owner, "POST", "/v1/leases/clear-quarantine", map[string]string{"lease": handle}, http.StatusOK)
					}
					cmd = n.readFrame(t, mode)
				}
			}
			if mode != "self heal" {
				if cmd.LeaseID != lid || cmd.ReclaimID == "" {
					t.Fatalf("invalid recovery command: %+v", cmd)
				}
				h.g.applyReclaimResult(proto.WSMessage{Type: proto.WSReclaimResult, Status: proto.ReclaimOK, Device: "mac1", LeaseID: lid, ReclaimID: cmd.ReclaimID, Op: cmd.Op, Resources: cmd.Resources})
			}
			acquireBody(t, h, newcomer, request, http.StatusConflict)
			select {
			case result := <-entry.ch:
				if result.err != nil || result.l.HolderTokenID != id.tokenID {
					t.Fatalf("queued holder did not receive the resource: %+v", result)
				}
				if msg := n.readFrame(t, "queued holder's grant"); msg.Type != proto.WSLeaseUpdate || msg.Op != "grant" || msg.Lease == nil || msg.Lease.ID != result.l.ID {
					t.Fatalf("queued holder's grant frame: %+v", msg)
				}
			default:
				t.Fatal("recovery did not grant to the queued holder before the immediate request")
			}
		})
	}
}
