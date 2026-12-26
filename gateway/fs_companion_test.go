package gateway

import (
	"database/sql"
	"testing"

	fsdecl "github.com/zlxlabs/agent-remote-use/adapter/fs/decl"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestFSCompanionAllowsParallelBrowserLeasesAndReclaim(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	p1 := []string{"browser:webbridge:p1", lease.ResourceFS}
	p2 := []string{"browser:webbridge:p2", lease.ResourceFS}
	holdings := []lease.Holding{{LeaseID: "lease-one", Device: "mac1", Resources: p1}}
	if err := lease.CheckAcquire("mac1", p2, holdings, nil); err != nil {
		t.Fatalf("second browser + fs lease blocked: %v", err)
	}
	if err := lease.CheckAcquire("mac1", p1, []lease.Holding{{LeaseID: "lease-two", Device: "mac1", Resources: p2}}, nil); err != nil {
		t.Fatalf("first browser + fs lease blocked by second: %v", err)
	}

	h.addDevice(t, "mac1")
	a := h.createAgent(t, "mac1:browser:webbridge:p1", "mac1:fs")
	first := h.insertLeaseForToken(t, a, "mac1", p1...)
	markLeasePending(t, h, first.ID, proto.ReclaimRelease)
	unblocked := make(chan struct{})
	close(unblocked)
	h.g.mu.Lock()
	h.g.conns["mac1"] = &wsSession{blockWrite: unblocked, writeEntered: make(chan struct{}, 1)}
	h.g.mu.Unlock()
	if err := h.g.startReclaim("mac1", first.ID); err != nil {
		t.Fatal(err)
	}
	h.g.mu.Lock()
	delete(h.g.conns, "mac1")
	delete(h.g.reclaimInFlight, "mac1")
	h.g.mu.Unlock()
	var state string
	if err := h.g.db.QueryRow(`SELECT state FROM resource_states WHERE device = ? AND resource = ?`, "mac1", lease.ResourceFS).Scan(&state); err != sql.ErrNoRows {
		t.Fatalf("fs got resource state during reclaim: state=%q err=%v", state, err)
	}
	assertResourceState(t, h, "mac1", "browser:webbridge:p1", lease.StateDraining)
	states, err := h.g.loadResourceStates()
	if err != nil {
		t.Fatal(err)
	}
	if err := lease.CheckAcquire("mac1", p2, holdings, states); err != nil {
		t.Fatalf("reclaiming p1/fs blocked p2/fs: %v", err)
	}
	if err := h.g.writeQuarantined("mac1", lease.ResourceFS, quarantineReclaimFailed, first.ID, "companion", false); err != nil {
		t.Fatal(err)
	}
	if err := h.g.db.QueryRow(`SELECT state FROM resource_states WHERE device = ? AND resource = ?`, "mac1", lease.ResourceFS).Scan(&state); err != sql.ErrNoRows {
		t.Fatalf("fs got quarantined state: state=%q err=%v", state, err)
	}

	// 同设备两个租约的共享 fs 在飞身份按回收身份隔离，不覆盖彼此，也不使
	// resumePendingReclaims 将另一个租约误判为被同一资源占用。
	h.g.registerReclaimInFlight("mac1", "rcl-one", p1)
	h.g.registerReclaimInFlight("mac1", "rcl-two", p2)
	if !h.g.reclaimResultCurrentLocked(proto.WSMessage{ReclaimID: "rcl-one", LeaseID: "lease-one", Device: "mac1", Resources: []string{lease.ResourceFS}}) ||
		!h.g.reclaimResultCurrentLocked(proto.WSMessage{ReclaimID: "rcl-two", LeaseID: "lease-two", Device: "mac1", Resources: []string{lease.ResourceFS}}) {
		t.Fatal("parallel fs reclaim identities overwrote one another")
	}
	h.g.unregisterReclaimInFlightByID("mac1", "rcl-one")
	if !h.g.reclaimResultCurrentLocked(proto.WSMessage{ReclaimID: "rcl-two", LeaseID: "lease-two", Device: "mac1", Resources: []string{lease.ResourceFS}}) {
		t.Fatal("first reclaim cleanup removed the other lease fs identity")
	}
}

func TestFSCapabilityDeclarationAndTimeout(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	if caps, err := parseCapabilities("fs"); err != nil || len(caps) != 1 || caps[0] != "fs" {
		t.Fatalf("parse fs capability: caps=%v err=%v", caps, err)
	}
	h.bindResourceAdapter(t, "mac1", lease.ResourceFS, fsdecl.Name)
	id := &identity{tokenID: "agent", kind: proto.KindAgent}
	if err := h.g.checkCapability(id, "mac1", lease.ResourceFS, "stat"); !proto.Is(err, proto.CAPABILITY_DENIED) {
		t.Fatalf("fs capability absent should be denied, got %v", err)
	}
	id.capabilities = lease.ResourceFS
	if err := h.g.checkCapability(id, "mac1", lease.ResourceFS, "stat"); err != nil {
		t.Fatalf("fs capability token denied: %v", err)
	}
	if got, err := h.g.callTimeoutFor("mac1", lease.ResourceFS, "wait"); err != nil || got != proto.ExecCallTimeout {
		t.Fatalf("fs call timeout=%v err=%v want=%v", got, err, proto.ExecCallTimeout)
	}
	if got := h.g.capabilityOf("mac1", lease.ResourceFS, "stat"); got != "fs" {
		t.Fatalf("fs declaration capability=%q", got)
	}
}
