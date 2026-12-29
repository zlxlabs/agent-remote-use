package gateway

import (
	"log"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/lease"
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
				if err := h.g.persistQuarantine(h.g.db, "mac1", "echo", reason, lid, inflightQuarantineDetail, bootID, false, nil); err != nil {
					t.Fatal(err)
				}
				if mode == "self heal" {
					if err := h.g.saveReclaimStuckCallsLocked(lid, bootID, []proto.ReclaimStuckCall{{DispatchID: "d_recovery", Resource: "echo", Tool: "echo"}}); err != nil {
						t.Fatal(err)
					}
					h.g.applyReclaimHeal("mac1", proto.WSMessage{
						Type: proto.WSReclaimHealed, LeaseID: lid, Device: "mac1", BootID: bootID,
						Resources: []string{"echo"}, OriginalReason: inflightQuarantineDetail, ReturnedDispatchIDs: &[]string{"d_recovery"},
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
				h.g.applyReclaimResult(proto.WSMessage{Type: proto.WSReclaimResult, Status: proto.ReclaimOK, Device: "mac1", LeaseID: lid, ReclaimID: cmd.ReclaimID, Op: cmd.Op, Resources: cmd.Resources, ResourceVerdicts: readyVerdicts(1, "echo")})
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

func TestRevalidatePreservesForcedDesktopQuarantine(t *testing.T) {
	for _, reason := range []string{proto.ReclaimRevoke, proto.ReclaimRestart} {
		t.Run(reason, func(t *testing.T) {
			logged := make(chan struct{}, 1)
			previous := log.Writer()
			log.SetOutput(testLogSink(func(p []byte) {
				if strings.Contains(string(p), "reclaim-disposition-quarantined") {
					select {
					case logged <- struct{}{}:
					default:
					}
				}
			}))
			t.Cleanup(func() { log.SetOutput(previous) })
			h := startGateway(t)
			n := dialFakeNode(t, h, "mac1", h.addDevice(t, "mac1"), map[string]string{"desktop:agent-desktop": "desktop"})
			owner := h.createAgent(t, "mac1:desktop:agent-desktop")
			id := pendingLease(t, h, owner, "desktop:agent-desktop", reason, "rcl_initial")
			n.readFrame(t, "grant")
			if err := h.g.setResourceState("mac1", "desktop:agent-desktop", "draining"); err != nil {
				t.Fatal(err)
			}
			h.g.applyReclaimResult(proto.WSMessage{
				Type: proto.WSReclaimResult, Op: reason, LeaseID: leaseRawID(id), Device: "mac1",
				Resources: []string{"desktop:agent-desktop"}, ReclaimID: "rcl_initial", Status: proto.ReclaimDraining,
				ResourceVerdicts: []proto.ResourceVerdict{{Resource: "desktop:agent-desktop", Clean: proto.CleanProven, Ready: false, Seq: 1}},
			})
			cmd := n.readFrame(t, "revalidate")
			if cmd.Op != proto.ReclaimRevalidate || cmd.LeaseID != leaseRawID(id) {
				t.Fatalf("revalidate command: %+v", cmd)
			}
			if _, err := h.g.db.Exec(`UPDATE resource_states SET lease_id = 'l_new_owner' WHERE device = ? AND resource = ?`, "mac1", "desktop:agent-desktop"); err != nil {
				t.Fatal(err)
			}
			h.g.applyReclaimResult(proto.WSMessage{Type: proto.WSReclaimResult, Op: cmd.Op, LeaseID: cmd.LeaseID, Device: "mac1", Resources: cmd.Resources, ReclaimID: cmd.ReclaimID, Status: proto.ReclaimOK, ResourceVerdicts: []proto.ResourceVerdict{{Resource: "desktop:agent-desktop", Clean: proto.CleanProven, Ready: true, Seq: 2}}})
			state, _, _ := readResourceRow(t, h, "mac1", "desktop:agent-desktop")
			if state != "draining" {
				t.Fatalf("late revalidate changed newer occupancy to %s", state)
			}
			// The base revalidation path advances the pending lease after an OK
			// result. Consume its separately registered command before restoring
			// this test's original owner and revalidation flight.
			next := n.readFrame(t, "pending reclaim after stale revalidation")
			if next.Type != proto.WSReclaim || next.LeaseID != leaseRawID(id) || next.ReclaimID == "" {
				t.Fatalf("pending reclaim=%+v", next)
			}
			h.g.unregisterReclaimInFlightByID("mac1", next.ReclaimID)
			if _, err := h.g.db.Exec(`UPDATE resource_states SET lease_id = ? WHERE device = ? AND resource = ?`, leaseRawID(id), "mac1", "desktop:agent-desktop"); err != nil {
				t.Fatal(err)
			}
			seedReclaimID(t, h, "mac1", cmd.ReclaimID, "desktop:agent-desktop")
			h.g.applyReclaimResult(proto.WSMessage{
				Type: proto.WSReclaimResult, Op: cmd.Op, LeaseID: cmd.LeaseID, Device: "mac1", Resources: cmd.Resources,
				ReclaimID: cmd.ReclaimID, Status: proto.ReclaimOK,
				ResourceVerdicts: []proto.ResourceVerdict{{Resource: "desktop:agent-desktop", Clean: proto.CleanProven, Ready: true, Seq: 2}},
			})
			state, gotReason, _ := readResourceRow(t, h, "mac1", "desktop:agent-desktop")
			if state != "quarantined" || gotReason != reason {
				t.Fatalf("state=%q reason=%q, want quarantined/%s", state, gotReason, reason)
			}
			select {
			case <-logged:
			default:
				t.Fatal("missing reclaim-disposition-quarantined log")
			}
			if reason == proto.ReclaimRevoke {
				h.do(t, owner, "POST", "/v1/leases/clear-quarantine", map[string]string{"lease": id}, http.StatusConflict)
				h.do(t, h.admin, "POST", "/v1/admin/devices/clear", map[string]string{"name": "mac1"}, http.StatusOK)
			} else {
				h.do(t, owner, "POST", "/v1/leases/clear-quarantine", map[string]string{"lease": id}, http.StatusOK)
			}
			clear := n.readFrame(t, "clear")
			if clear.Op != "clear" || clear.LeaseID != leaseRawID(id) {
				t.Fatalf("clear command: %+v", clear)
			}
			h.g.applyReclaimResult(proto.WSMessage{Type: proto.WSReclaimResult, Op: clear.Op, LeaseID: clear.LeaseID, Device: "mac1", Resources: clear.Resources, ReclaimID: clear.ReclaimID, Status: proto.ReclaimOK, ResourceVerdicts: []proto.ResourceVerdict{{Resource: "desktop:agent-desktop", Clean: proto.CleanProven, Ready: true, Seq: 3}}})
			state, _, _ = readResourceRow(t, h, "mac1", "desktop:agent-desktop")
			if state != "available" {
				t.Fatalf("after authorized clear state=%q", state)
			}
		})
	}
	for _, tc := range []struct{ partial, whole, want string }{
		{proto.ReclaimRelease, proto.ReclaimRevoke, "available"},
		{proto.ReclaimRevoke, proto.ReclaimRelease, "quarantined"},
	} {
		t.Run("partial-"+tc.partial+"-whole-"+tc.whole, func(t *testing.T) {
			const desktop = "desktop:agent-desktop"
			h := startGateway(t)
			h.addDevice(t, "mac1")
			setOnline(t, h, "mac1")
			h.declareResources(t, "mac1", desktop, "echo")
			owner := h.createAgent(t, "mac1:"+desktop, "mac1:echo")
			id := leaseRawID(leaseIDFrom(t, acquireBody(t, h, owner, map[string]any{"device": "mac1", "resources": []string{desktop, "echo"}}, http.StatusOK)))
			l, err := h.g.getLease(id)
			if err != nil {
				t.Fatal(err)
			}
			l, err = h.g.relinquishResource(h.g.clock.Now(), l, desktop, tc.partial)
			if err != nil {
				t.Fatal(err)
			}
			if err := h.g.updateReclaim(lease.MarkReclaimPending(h.g.clock.Now(), l, tc.whole)); err != nil {
				t.Fatal(err)
			}
			if _, err := h.g.db.Exec(`INSERT INTO resource_states(device, resource, state, reason, lease_id, updated_at) VALUES (?, ?, 'draining', ?, ?, 0)`, "mac1", desktop, drainWaitingHealth, id); err != nil {
				t.Fatal(err)
			}
			seedReclaimID(t, h, "mac1", "rcl_partial", desktop)
			h.g.applyReclaimResult(proto.WSMessage{Type: proto.WSReclaimResult, Op: proto.ReclaimRevalidate, LeaseID: id, Device: "mac1", Resources: []string{desktop}, ReclaimID: "rcl_partial", Status: proto.ReclaimOK, ResourceVerdicts: []proto.ResourceVerdict{{Resource: desktop, Clean: proto.CleanProven, Ready: true, Seq: 1}}})
			state, reason, _ := readResourceRow(t, h, "mac1", desktop)
			if state != tc.want || tc.want == "quarantined" && reason != tc.partial {
				t.Fatalf("state=%s reason=%s, want %s based on %s", state, reason, tc.want, tc.partial)
			}
		})
	}
}

// 普通部分归还写下的资源原因在占用解除后仍然有效。桌面已释放且仍在等健康时，
// 随后的整租 restart 不能在重验成功后把这次归还改判成隔离。
func TestReleasedPartialDesktopIgnoresLaterRestart(t *testing.T) {
	const desktop = "desktop:agent-desktop"
	h := startGateway(t)
	h.addDevice(t, "mac1")
	setOnline(t, h, "mac1")
	h.declareResources(t, "mac1", desktop, "echo")
	owner := h.createAgent(t, "mac1:"+desktop, "mac1:echo")
	id := leaseRawID(leaseIDFrom(t, acquireBody(t, h, owner, map[string]any{"device": "mac1", "resources": []string{desktop, "echo"}}, http.StatusOK)))
	l, err := h.g.getLease(id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = h.g.relinquishResource(h.g.clock.Now(), l, desktop, proto.ReclaimRelease); err != nil {
		t.Fatal(err)
	}
	if err := h.g.setResourceState("mac1", desktop, lease.StateDraining); err != nil {
		t.Fatal(err)
	}
	seedReclaimID(t, h, "mac1", "rcl_partial_health", desktop)
	h.g.applyReclaimResult(proto.WSMessage{
		Type: proto.WSReclaimResult, Op: proto.ReclaimRelease, LeaseID: id, Device: "mac1",
		Resources: []string{desktop}, ReclaimID: "rcl_partial_health", Status: proto.ReclaimDraining,
		ResourceVerdicts: []proto.ResourceVerdict{{Resource: desktop, Clean: proto.CleanProven, Ready: false, Seq: 1}},
	})
	if err := finishResourceOccupancy(h.g.db, id, "mac1", desktop, h.g.clock.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	l, err = h.g.getLease(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.g.updateReclaim(lease.MarkReclaimPending(h.g.clock.Now(), l, proto.ReclaimRestart)); err != nil {
		t.Fatal(err)
	}
	var resourceReason, endReason, waiting string
	var released bool
	if err := h.g.db.QueryRow(`SELECT r.reclaim_reason, r.released_at IS NOT NULL, l.end_reason, s.state
		FROM lease_resources r JOIN leases l ON l.id = r.lease_id
		JOIN resource_states s ON s.device = r.device AND s.resource = r.resource
		WHERE r.lease_id = ? AND r.resource = ?`, id, desktop).Scan(&resourceReason, &released, &endReason, &waiting); err != nil {
		t.Fatal(err)
	}
	if resourceReason != proto.ReclaimRelease || !released || endReason != proto.ReclaimRestart || waiting != lease.StateDraining {
		t.Fatalf("setup reason=%q released=%v end=%q state=%q", resourceReason, released, endReason, waiting)
	}
	seedReclaimID(t, h, "mac1", "rcl_revalidate_partial", desktop)
	h.g.applyReclaimResult(proto.WSMessage{
		Type: proto.WSReclaimResult, Op: proto.ReclaimRevalidate, LeaseID: id, Device: "mac1",
		Resources: []string{desktop}, ReclaimID: "rcl_revalidate_partial", Status: proto.ReclaimOK,
		ResourceVerdicts: []proto.ResourceVerdict{{Resource: desktop, Clean: proto.CleanProven, Ready: true, Seq: 2}},
	})
	state, reason, _ := readResourceRow(t, h, "mac1", desktop)
	if state != lease.StateAvailable {
		t.Fatalf("state=%q reason=%q, want available; released partial release must beat the later restart", state, reason)
	}
}

func TestTerminalReclaimReevaluatesBrowserWaiter(t *testing.T) {
	const desktop, browser = "desktop:agent-desktop", "browser:webbridge:p1"
	for _, terminal := range []string{"tool_unavailable", "already unavailable", "quarantined", "commit failure"} {
		t.Run(terminal, func(t *testing.T) {
			h := startGateway(t)
			n := dialFakeNode(t, h, "mac1", h.addDevice(t, "mac1"), map[string]string{desktop: "desktop", browser: "webbridge"})
			owner := h.createAgent(t, "mac1:"+desktop)
			waiting := h.createAgent(t, "mac1:"+browser)
			id := pendingLease(t, h, owner, desktop, proto.ReclaimRelease, "rcl_terminal")
			n.readFrame(t, "grant")
			if err := h.g.setResourceState("mac1", desktop, "draining"); err != nil {
				t.Fatal(err)
			}
			ident, err := h.g.lookupToken(waiting)
			if err != nil {
				t.Fatal(err)
			}
			entry := &queueEntry{leaseID: mustLeaseID(t), device: "mac1", tokenID: ident.tokenID, wants: []string{browser}, ttl: time.Minute, ch: make(chan queueResult, 1)}
			h.g.mu.Lock()
			h.g.enqueueLocked(entry)
			_, err = h.g.pumpLocked(h.g.clock.Now(), "mac1")
			h.g.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			select {
			case result := <-entry.ch:
				t.Fatalf("draining resolved waiter: %+v", result)
			default:
			}
			if terminal == "commit failure" {
				for _, statement := range []string{
					`CREATE TABLE queue_test_parent (id INTEGER PRIMARY KEY)`,
					`CREATE TABLE queue_test_child (id INTEGER REFERENCES queue_test_parent(id) DEFERRABLE INITIALLY DEFERRED)`,
					`CREATE TRIGGER queue_test_commit_failure AFTER UPDATE ON resource_states BEGIN INSERT INTO queue_test_child VALUES (1); END`,
				} {
					if _, err := h.g.db.Exec(statement); err != nil {
						t.Fatal(err)
					}
				}
			}
			if terminal == "already unavailable" {
				if _, err := h.g.db.Exec(`UPDATE resource_states SET state = ?, reason = ? WHERE device = ? AND resource = ?`,
					lease.StateToolUnavail, "unready", "mac1", desktop); err != nil {
					t.Fatal(err)
				}
			}
			v := proto.ResourceVerdict{Resource: desktop, Clean: proto.CleanProven, Ready: false, FailedStep: proto.ReclaimStepHealth, Reason: "unready", Seq: 1}
			if terminal == "quarantined" {
				v.Clean = proto.CleanUnknown
				v.ActorPossible = true
				v.FailedStep = proto.ReclaimStepAdapterCleanup
			}
			h.g.applyReclaimResult(proto.WSMessage{Type: proto.WSReclaimResult, Op: proto.ReclaimRelease, LeaseID: leaseRawID(id), Device: "mac1", Resources: []string{desktop}, ReclaimID: "rcl_terminal", Status: proto.ReclaimOK, ResourceVerdicts: []proto.ResourceVerdict{v}})
			if terminal == "commit failure" {
				state, _, _ := readResourceRow(t, h, "mac1", desktop)
				if state != "draining" {
					t.Fatalf("failed commit changed state to %s", state)
				}
				select {
				case result := <-entry.ch:
					t.Fatalf("failed commit resolved waiter: %+v", result)
				default:
				}
				return
			}
			select {
			case result := <-entry.ch:
				if terminal == "quarantined" && !proto.Is(result.err, proto.DEVICE_UNAVAILABLE) {
					t.Fatalf("result=%+v, want DEVICE_UNAVAILABLE", result)
				}
				if (terminal == "tool_unavailable" || terminal == "already unavailable") && (result.err != nil || result.l == nil) {
					t.Fatalf("result=%+v, want grant", result)
				}
			default:
				t.Fatal("terminal reclaim did not resolve waiter")
			}
		})
	}
}

func TestRevalidateHistoricalDrainingWithoutOccupancy(t *testing.T) {
	for _, tc := range []struct{ name, resource, adapter, reason, want string }{
		{"browser empty owner", "browser:webbridge:p1", "webbridge", proto.ReclaimRelease, lease.StateAvailable},
		{"desktop released revoke", "desktop:agent-desktop", "desktop", proto.ReclaimRevoke, lease.StateQuarantined},
		{"desktop released release", "desktop:agent-desktop", "desktop", proto.ReclaimRelease, lease.StateAvailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := startGateway(t)
			n := dialFakeNode(t, h, "mac1", h.addDevice(t, "mac1"), map[string]string{tc.resource: tc.adapter})
			owner := h.createAgent(t, "mac1:"+tc.resource)
			handle := leaseIDFrom(t, acquireBody(t, h, owner, map[string]any{"device": "mac1", "resource": tc.resource}, http.StatusOK))
			n.readFrame(t, "grant")
			id := leaseRawID(handle)
			markLeasePending(t, h, id, tc.reason)
			if err := finishResourceOccupancy(h.g.db, id, "mac1", tc.resource, h.g.clock.Now().Unix()); err != nil {
				t.Fatal(err)
			}
			if err := h.g.clearCompletedReclaim(id); err != nil {
				t.Fatal(err)
			}
			if err := h.g.setResourceState("mac1", tc.resource, lease.StateDraining); err != nil {
				t.Fatal(err)
			}
			var stateLease string
			if err := h.g.db.QueryRow(`SELECT lease_id FROM resource_states WHERE device='mac1' AND resource=?`, tc.resource).Scan(&stateLease); err != nil || stateLease != "" {
				t.Fatalf("draining owner=%q err=%v", stateLease, err)
			}
			h.g.revalidateDraining("mac1")
			cmd := n.readFrame(t, "historical revalidate")
			if cmd.Op != proto.ReclaimRevalidate || cmd.LeaseID != id {
				t.Fatalf("historical revalidate=%+v", cmd)
			}
			h.g.applyReclaimResult(proto.WSMessage{Type: proto.WSReclaimResult, Op: cmd.Op, LeaseID: cmd.LeaseID, Device: "mac1", Resources: cmd.Resources, ReclaimID: cmd.ReclaimID, Status: proto.ReclaimOK, ResourceVerdicts: []proto.ResourceVerdict{{Resource: tc.resource, Clean: proto.CleanProven, Ready: true, Seq: 1}}})
			state, reason, _ := readResourceRow(t, h, "mac1", tc.resource)
			if state != tc.want || tc.want == lease.StateQuarantined && reason != tc.reason {
				t.Fatalf("state=%q reason=%q, want %q/%q", state, reason, tc.want, tc.reason)
			}
		})
	}
}
