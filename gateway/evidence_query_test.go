package gateway

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestEvidenceExportFindsPreviousLeaseForResource(t *testing.T) {
	clock := newStepClock()
	h := startGatewayClock(t, clock)
	node := dialFakeNode(t, h, "mac1", h.addDevice(t, "mac1"), map[string]string{
		"echo": "echo", lease.ResourceDesktop: "desktop",
	})
	const desktop = "mac1:" + lease.ResourceDesktop
	// 前约仅归还 desktop，仍持有 echo；证据应区分进行中与原因未知的已结束租约。
	firstAgent := h.createAgent(t, desktop, "mac1:echo")
	first := h.insertLeaseForToken(t, firstAgent, "mac1", lease.ResourceDesktop, "echo")
	clock.Add(time.Second)
	h.do(t, firstAgent, http.MethodPost, "/v1/leases/release", map[string]string{
		"lease_id": first.ID + ".handle-secret", "resource": lease.ResourceDesktop,
	}, http.StatusOK)
	if update := node.readFrame(t, "release pushes remaining grants"); update.Type != proto.WSLeaseUpdate ||
		update.Lease == nil || update.Lease.ID != first.ID {
		t.Fatalf("release update=%+v, want lease_update for %s", update, first.ID)
	}
	order := node.readFrame(t, "desktop reclaim dispatch")
	if order.Type != proto.WSReclaim || order.LeaseID != first.ID || order.ReclaimID == "" ||
		!slices.Equal(order.Resources, []string{lease.ResourceDesktop}) {
		t.Fatalf("desktop reclaim=%+v, want partial reclaim of %s", order, lease.ResourceDesktop)
	}
	node.send(t, proto.WSMessage{Type: proto.WSReclaimResult, Device: "mac1", LeaseID: first.ID,
		Op: order.Reason, Resources: order.Resources, Status: proto.ReclaimOK, ReclaimID: order.ReclaimID})
	waitFor(t, "desktop occupancy released", func() bool {
		var released bool
		return h.g.db.QueryRow(`SELECT released_at IS NOT NULL FROM lease_resources
			WHERE lease_id = ? AND resource = ?`, first.ID, lease.ResourceDesktop).Scan(&released) == nil && released
	})
	clock.Add(time.Second)
	agent := h.createAgent(t, desktop)
	current := h.insertLeaseForToken(t, agent, "mac1", lease.ResourceDesktop)

	assertPreviousLeaseEvidence(t, h, agent, current.ID, lease.ResourceDesktop, first.ID, "", false)
}

func TestEvidenceExportUsesPersistedLeaseEndReason(t *testing.T) {
	for _, reason := range []string{"expired", "release"} {
		t.Run(reason, func(t *testing.T) {
			clock := newStepClock()
			h := startGatewayClock(t, clock)
			h.g.stopSweeper()
			node := dialFakeNode(t, h, "mac1", h.addDevice(t, "mac1"), map[string]string{"echo": "echo"})
			agent := h.createAgent(t, "mac1:echo")
			request := map[string]any{"device": "mac1", "resource": "echo", "ttl_seconds": 1}
			first := leaseIDFrom(t, acquireBody(t, h, agent, request, http.StatusOK))
			id := leaseRawID(first)
			node.readFrame(t, "original grant")
			if reason == "expired" {
				clock.Add(2 * time.Second)
				h.g.sweepExpiredNow()
			} else {
				h.do(t, agent, http.MethodPost, "/v1/leases/release", map[string]string{"lease_id": first}, http.StatusOK)
			}
			node.readFrame(t, "end lease update")
			order := node.readFrame(t, "reclaim dispatch")
			if order.Type != proto.WSReclaim || order.LeaseID != id || order.Reason != reason {
				t.Fatalf("reclaim=%+v, want reason %q for %s", order, reason, id)
			}
			node.send(t, proto.WSMessage{Type: proto.WSReclaimResult, Device: "mac1", LeaseID: id, Op: order.Reason,
				Status: proto.ReclaimOK, ReclaimID: order.ReclaimID})
			waitFor(t, "reclaim finalized and transient reason cleared", func() bool {
				var done bool
				return h.g.db.QueryRow(`SELECT released_at IS NOT NULL AND reclaim_pending_at IS NULL AND reclaim_reason = ''
					FROM leases WHERE id = ?`, id).Scan(&done) == nil && done
			})
			var stored string
			if err := h.g.db.QueryRow(`SELECT end_reason FROM leases WHERE id = ?`, id).Scan(&stored); err != nil || stored != reason {
				t.Fatalf("stored end_reason=%q err=%v, want %q", stored, err, reason)
			}
			clock.Add(time.Second)
			current := leaseIDFrom(t, acquireBody(t, h, agent, request, http.StatusOK))
			assertPreviousLeaseEvidence(t, h, agent, current, "echo", id, reason, reason == "release")
		})
	}
}

func assertPreviousLeaseEvidence(t *testing.T, h *harness, agent, current, resource, first, reason string, normal bool) {
	t.Helper()
	raw := h.do(t, agent, http.MethodGet, "/v1/leases/"+current+"/evidence", nil, http.StatusOK)
	record := evidenceJSONFromTar(t, raw)
	var previous map[string]struct {
		LeaseID       string `json:"lease_id"`
		EndedNormally *bool  `json:"ended_normally"`
		EndReason     string `json:"end_reason"`
	}
	if err := json.Unmarshal(record["previous_lease_ended_normally"], &previous); err != nil {
		t.Fatal(err)
	}
	p := previous[resource]
	if p.LeaseID != first || p.EndedNormally == nil || *p.EndedNormally != normal || p.EndReason != reason {
		t.Fatalf("previous=%s, want %s with ended_normally=%v end_reason=%q", record["previous_lease_ended_normally"], first, normal, reason)
	}
}
