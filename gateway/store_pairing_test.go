package gateway

import (
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestPairingApproveConflictLeavesNoHalfState(t *testing.T) {
	t.Parallel()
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

func TestPairingCollectRevokesPreviousNodeToken(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	reply := dialHello(t, h, nodeToken, proto.WSMessage{
		Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: "dev1", BootID: "boot_pairing",
		InflightDispatchIDs: []string{}, ResourceAdapters: map[string]string{"echo": "echo"},
	})
	if reply.Type != "hello_ok" {
		t.Fatalf("hello reply=%+v, want hello_ok", reply)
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
