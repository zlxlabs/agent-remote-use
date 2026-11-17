package gateway

import (
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestPairingApproveConflictLeavesNoHalfState(t *testing.T) {
	h := startGateway(t)
	agentID, _ := createAgentID(t, h)
	id, secret, _, err := h.g.createPairing(agentID, 600)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.g.redeemPairing(id, secret, "sess", "mac1", "linux", []string{"echo"}); err != nil {
		t.Fatal(err)
	}
	_ = h.addDevice(t, "mac1")
	if _, err := h.g.db.Exec(`UPDATE devices SET last_seen = ? WHERE name = ?`, h.g.clock.Now().Unix(), "mac1"); err != nil {
		t.Fatal(err)
	}
	_, err = h.g.approvePairing(id, []string{"echo"})
	if !proto.Is(err, proto.CONFLICT) {
		t.Fatalf("want CONFLICT got %v", err)
	}
	state, err := h.g.pairingState(id)
	if err != nil || state != pairingPending {
		t.Fatalf("state=%s err=%v", state, err)
	}
	n, err := h.g.pairingGrantCount(agentID, "mac1", "echo")
	if err != nil || n != 0 {
		t.Fatalf("grant leaked n=%d err=%v", n, err)
	}
}

func TestPairingApproveReplacesNeverConnectedDeviceAndRevokesTokens(t *testing.T) {
	h := startGateway(t)
	agentID, _ := createAgentID(t, h)
	firstID, firstSecret, _, err := h.g.createPairing(agentID, 600)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.g.redeemPairing(firstID, firstSecret, "sess1", "dev1", "linux", []string{"echo"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.approvePairing(firstID, []string{"echo"}); err != nil {
		t.Fatal(err)
	}
	_, _, oldNodeToken, _, err := h.g.collectPairing(firstID, "sess1")
	if err != nil || oldNodeToken == "" {
		t.Fatalf("collect original pairing: token=%q err=%v", oldNodeToken, err)
	}
	oldIdentity, err := h.g.lookupToken(oldNodeToken)
	if err != nil {
		t.Fatal(err)
	}
	extraToken, extraRecord, err := newToken(proto.KindNode, "", "dev1")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.g.insertToken(extraRecord); err != nil {
		t.Fatal(err)
	}
	if err := h.g.grantExactResources(agentID, []resourceGrant{{device: "dev1", resource: "desktop:agent-desktop"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.db.Exec(`INSERT INTO resource_states(device, resource, state, updated_at) VALUES (?, ?, ?, ?)`,
		"dev1", "desktop:agent-desktop", "quarantined", h.g.clock.Now().Unix()); err != nil {
		t.Fatal(err)
	}

	secondID, secondSecret, _, err := h.g.createPairing(agentID, 600)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.g.redeemPairing(secondID, secondSecret, "sess2", "dev1", "windows", []string{"echo"}); err != nil {
		t.Fatal(err)
	}
	if device, err := h.g.approvePairing(secondID, []string{"echo"}); err != nil || device != "dev1" {
		t.Fatalf("replacement approve: device=%q err=%v", device, err)
	}
	for _, token := range []string{oldNodeToken, extraToken} {
		if _, err := h.g.lookupToken(token); err == nil {
			t.Fatalf("old node token %q remains valid", token)
		}
	}
	assertNodeWSUnauthorized(t, h, oldNodeToken)
	var revokedTokens int
	if err := h.g.db.QueryRow(`SELECT COUNT(1) FROM tokens WHERE kind = ? AND device = ? AND revoked_at IS NOT NULL`,
		proto.KindNode, "dev1").Scan(&revokedTokens); err != nil {
		t.Fatal(err)
	}
	if revokedTokens != 2 {
		t.Fatalf("revoked node tokens=%d want=2", revokedTokens)
	}
	oldGrantCount, err := h.g.pairingGrantCount(agentID, "dev1", "desktop:agent-desktop")
	if err != nil || oldGrantCount != 0 {
		t.Fatalf("old grant count=%d err=%v", oldGrantCount, err)
	}
	newGrantCount, err := h.g.pairingGrantCount(agentID, "dev1", "echo")
	if err != nil || newGrantCount != 1 {
		t.Fatalf("new grant count=%d err=%v", newGrantCount, err)
	}
	var resourceStates, devices int
	if err := h.g.db.QueryRow(`SELECT COUNT(1) FROM resource_states WHERE device = ?`, "dev1").Scan(&resourceStates); err != nil {
		t.Fatal(err)
	}
	if err := h.g.db.QueryRow(`SELECT COUNT(1) FROM devices WHERE name = ?`, "dev1").Scan(&devices); err != nil {
		t.Fatal(err)
	}
	if resourceStates != 0 || devices != 1 {
		t.Fatalf("resource states=%d devices=%d", resourceStates, devices)
	}
	var currentNodeTokenID string
	if err := h.g.db.QueryRow(`SELECT node_token_id FROM devices WHERE name = ?`, "dev1").Scan(&currentNodeTokenID); err != nil {
		t.Fatal(err)
	}
	if currentNodeTokenID == oldIdentity.tokenID {
		t.Fatal("replacement kept old node token ID")
	}
}

func TestPairingApproveConflictWhenDeviceHasLeaseRecord(t *testing.T) {
	h := startGateway(t)
	agentID, _ := createAgentID(t, h)
	id, secret, _, err := h.g.createPairing(agentID, 600)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.g.redeemPairing(id, secret, "sess", "leased-device", "linux", []string{"echo"}); err != nil {
		t.Fatal(err)
	}
	_ = h.addDevice(t, "leased-device")
	if _, err := h.g.db.Exec(`INSERT INTO leases(id, device, holder_token_id, ttl_seconds, created_at, expires_at) VALUES (?, ?, ?, ?, ?, ?)`,
		"lease-history", "leased-device", "holder", 60, 1, 61); err != nil {
		t.Fatal(err)
	}
	_, err = h.g.approvePairing(id, []string{"echo"})
	const wantConflict = "CONFLICT: device already exists and has connected before; run aru join with --device-name <new-name>"
	if !proto.Is(err, proto.CONFLICT) || err.Error() != wantConflict {
		t.Fatalf("want %q for device with lease history, got %v", wantConflict, err)
	}
	state, err := h.g.pairingState(id)
	if err != nil || state != pairingPending {
		t.Fatalf("state=%s err=%v", state, err)
	}
}

func TestPairingCollectRevokesPreviousNodeToken(t *testing.T) {
	h := startGateway(t)
	agentID, _ := createAgentID(t, h)
	id, secret, _, err := h.g.createPairing(agentID, 600)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.g.redeemPairing(id, secret, "sess", "dev1", "linux", []string{"echo"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.approvePairing(id, []string{"echo"}); err != nil {
		t.Fatal(err)
	}
	_, _, tok1, _, err := h.g.collectPairing(id, "sess")
	if err != nil || tok1 == "" {
		t.Fatalf("first collect: tok=%q err=%v", tok1, err)
	}
	_, _, tok2, old, err := h.g.collectPairing(id, "sess")
	if err != nil || tok2 == "" || tok2 == tok1 {
		t.Fatalf("second collect: tok=%q old=%q err=%v", tok2, old, err)
	}
	id1, err := h.g.lookupToken(tok1)
	if err == nil && id1 != nil {
		t.Fatal("first token still valid")
	}
	id2, err := h.g.lookupToken(tok2)
	if err != nil || id2.kind != proto.KindNode {
		t.Fatalf("second token: %+v err=%v", id2, err)
	}
	var n int
	if err := h.g.db.QueryRow(`SELECT COUNT(1) FROM devices`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("devices=%d", n)
	}
}

func TestPairingApprovedCollectDeadlineExpiresAndRevokesNodeToken(t *testing.T) {
	clock := newStepClock()
	h := startGatewayClock(t, clock)
	agentID, _ := createAgentID(t, h)
	id, secret, _, err := h.g.createPairing(agentID, 600)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.g.redeemPairing(id, secret, "sess", "dev1", "linux", []string{"echo"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.approvePairing(id, []string{"echo"}); err != nil {
		t.Fatal(err)
	}
	_, _, nodeToken, _, err := h.g.collectPairing(id, "sess")
	if err != nil || nodeToken == "" {
		t.Fatalf("collect before deadline: token=%q err=%v", nodeToken, err)
	}
	if _, err := h.g.lookupToken(nodeToken); err != nil {
		t.Fatalf("node token invalid before deadline: %v", err)
	}

	clock.Add(time.Duration(pairingApproveTTL+1) * time.Second)
	if _, _, _, _, err := h.g.collectPairing(id, "sess"); !proto.Is(err, proto.PAIRING_REJECTED) {
		t.Fatalf("collect after deadline: %v", err)
	}
	state, err := h.g.pairingState(id)
	if err != nil || state != pairingExpired {
		t.Fatalf("state=%s err=%v", state, err)
	}
	if _, err := h.g.lookupToken(nodeToken); err == nil {
		t.Fatal("expired pairing node token still authenticates")
	}
}

func TestPairingConsumedDoesNotExpireAtCollectDeadline(t *testing.T) {
	clock := newStepClock()
	h := startGatewayClock(t, clock)
	agentID, _ := createAgentID(t, h)
	id, secret, _, err := h.g.createPairing(agentID, 600)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.g.redeemPairing(id, secret, "sess", "dev1", "linux", []string{"echo"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.approvePairing(id, []string{"echo"}); err != nil {
		t.Fatal(err)
	}
	_, _, nodeToken, _, err := h.g.collectPairing(id, "sess")
	if err != nil || nodeToken == "" {
		t.Fatalf("collect before deadline: token=%q err=%v", nodeToken, err)
	}
	identity, err := h.g.lookupToken(nodeToken)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.g.markPairingConsumed(identity.tokenID, "dev1"); err != nil {
		t.Fatal(err)
	}

	clock.Add(time.Duration(pairingApproveTTL+1) * time.Second)
	if _, _, _, _, err := h.g.collectPairing(id, "sess"); !proto.Is(err, proto.PAIRING_REJECTED) {
		t.Fatalf("collect consumed pairing: %v", err)
	}
	state, err := h.g.pairingState(id)
	if err != nil || state != pairingConsumed {
		t.Fatalf("state=%s err=%v", state, err)
	}
	if _, err := h.g.lookupToken(nodeToken); err != nil {
		t.Fatalf("consumed node token expired: %v", err)
	}
}

func TestPairingWrongSecretFailsClosed(t *testing.T) {
	h := startGateway(t)
	agentID, _ := createAgentID(t, h)
	id, secret, _, err := h.g.createPairing(agentID, 600)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < pairingMaxFail; i++ {
		if err := h.g.redeemPairing(id, "wrong", "sess", "d", "linux", []string{"echo"}); !proto.Is(err, proto.PAIRING_REJECTED) {
			t.Fatalf("try %d: %v", i, err)
		}
	}
	if err := h.g.redeemPairing(id, secret, "sess", "d", "linux", []string{"echo"}); !proto.Is(err, proto.PAIRING_REJECTED) {
		t.Fatalf("correct secret after lockout: %v", err)
	}
	state, err := h.g.pairingState(id)
	if err != nil || state != pairingFailed {
		t.Fatalf("state=%s err=%v", state, err)
	}
}

func TestPairingExpireUsesInjectedClock(t *testing.T) {
	clock := newStepClock()
	h := startGatewayClock(t, clock)
	agentID, _ := createAgentID(t, h)
	id, secret, _, err := h.g.createPairing(agentID, 10)
	if err != nil {
		t.Fatal(err)
	}
	clock.Add(11 * time.Second)
	if err := h.g.redeemPairing(id, secret, "sess", "d", "linux", []string{"echo"}); !proto.Is(err, proto.PAIRING_REJECTED) {
		t.Fatalf("expired redeem: %v", err)
	}
	state, err := h.g.pairingState(id)
	if err != nil || state != pairingExpired {
		t.Fatalf("state=%s err=%v", state, err)
	}
}

func TestGrantExactResourcesRejectsWildcard(t *testing.T) {
	h := startGateway(t)
	agentID, _ := createAgentID(t, h)
	_, err := parseExactGrants([]string{"*:echo"})
	if !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("wildcard: %v", err)
	}
	if err := h.g.grantExactResources(agentID, []resourceGrant{{device: "mac1", resource: "echo"}}); err != nil {
		t.Fatal(err)
	}
	n, err := h.g.pairingGrantCount(agentID, "mac1", "echo")
	if err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
}

func createAgentID(t *testing.T, h *harness) (id, plain string) {
	t.Helper()
	plain, rec, err := newToken(proto.KindAgent, "u1", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.g.insertToken(rec); err != nil {
		t.Fatal(err)
	}
	return rec.id, plain
}
