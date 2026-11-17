package gateway

import (
	"reflect"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestPairingReplacementApprovalReportsGrantDiffWithoutChangingGrants(t *testing.T) {
	h := startGateway(t)
	agentID, _ := createAgentID(t, h)
	oldToken := h.addDevice(t, "replace-me")
	if err := h.g.grantExactResources(agentID, []resourceGrant{
		{device: "replace-me", resource: "echo"},
		{device: "replace-me", resource: "desktop:agent-desktop"},
	}); err != nil {
		t.Fatal(err)
	}
	before := pairingDeviceGrantRows(t, h, "replace-me")
	id, secret, _, err := h.g.createPairingWithReplace(agentID, 600, "replace-me")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.g.redeemPairing(id, secret, "replace-session", "replace-me", "linux", []string{"echo", "browser:work"}); err != nil {
		t.Fatal(err)
	}
	device, replaced, diff, err := h.g.approvePairingDetailed(id, nil)
	if err != nil || !replaced || device != "replace-me" {
		t.Fatalf("approve device=%q replaced=%v err=%v", device, replaced, err)
	}
	if !reflect.DeepEqual(diff.OfferedNotGranted, []string{"browser:work"}) || !reflect.DeepEqual(diff.GrantedNotOffered, []string{"desktop:agent-desktop"}) {
		t.Fatalf("grant diff=%+v", diff)
	}
	after := pairingDeviceGrantRows(t, h, "replace-me")
	if !reflect.DeepEqual(after, before) {
		t.Fatalf("token_resources changed: before=%q after=%q", before, after)
	}
	var devices int
	if err := h.g.db.QueryRow(`SELECT COUNT(1) FROM devices WHERE name = ?`, "replace-me").Scan(&devices); err != nil || devices != 1 {
		t.Fatalf("device rows=%d err=%v", devices, err)
	}
	state, deviceName, nodeToken, oldID, err := h.g.collectPairing(id, "replace-session")
	if err != nil || state != pairingApproved || deviceName != "replace-me" || nodeToken == "" || oldID == "" {
		t.Fatalf("collect state=%s device=%s token_empty=%v old=%q err=%v", state, deviceName, nodeToken == "", oldID, err)
	}
	if _, err := h.g.lookupToken(oldToken); err == nil {
		t.Fatal("old node token still authenticates after collect")
	}
}

func TestPairingReplacementApproveRejectsNonemptyResources(t *testing.T) {
	h := startGateway(t)
	agentID, _ := createAgentID(t, h)
	h.addDevice(t, "replace-me")
	id, secret, _, err := h.g.createPairingWithReplace(agentID, 600, "replace-me")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.g.redeemPairing(id, secret, "replace-session", "replace-me", "linux", []string{"echo"}); err != nil {
		t.Fatal(err)
	}
	_, err = h.g.approvePairing(id, []string{"echo"})
	if !proto.Is(err, proto.BAD_REQUEST) || !strings.Contains(err.Error(), "replace keeps existing grants; resources must be empty") {
		t.Fatalf("approve with resources error=%v", err)
	}
}

func TestPairingReplacementApprovalPreconditions(t *testing.T) {
	for _, tc := range []struct {
		name       string
		want       string
		setupBlock func(*testing.T, *harness, string, string)
	}{
		{
			name: "platform mismatch",
			want: "replace platform must match existing device platform",
			setupBlock: func(t *testing.T, h *harness, device, _ string) {
				if _, err := h.g.db.Exec(`UPDATE devices SET platform = ? WHERE name = ?`, "darwin", device); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "pending reclaim lease",
			want: "replace device has active or pending-reclaim lease",
			setupBlock: func(t *testing.T, h *harness, device, agentID string) {
				_, err := h.g.db.Exec(`INSERT INTO leases(id, device, holder_token_id, ttl_seconds, created_at, expires_at, reclaim_pending_at, reclaim_reason) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
					"replace-lease", device, agentID, 60, 1, 2, 1, "pending")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := h.g.db.Exec(`INSERT INTO lease_resources(lease_id, device, resource) VALUES (?, ?, ?)`, "replace-lease", device, "echo"); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "running call",
			want: "replace device has running call",
			setupBlock: func(t *testing.T, h *harness, device, agentID string) {
				if err := h.g.insertCall(callRow{TokenID: agentID, CallID: "replace-call", ParamsHash: "hash", LeaseID: "lease", Device: device, Resource: "echo", Tool: "echo", Params: "{}", Status: proto.CallRunning}); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "quarantined resource",
			want: "replace device has quarantined resource",
			setupBlock: func(t *testing.T, h *harness, device, _ string) {
				if _, err := h.g.db.Exec(`INSERT INTO resource_states(device, resource, state, updated_at) VALUES (?, ?, ?, ?)`, device, "echo", lease.StateQuarantined, 1); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := startGateway(t)
			agentID, _ := createAgentID(t, h)
			h.addDevice(t, "replace-me")
			id, secret, _, err := h.g.createPairingWithReplace(agentID, 600, "replace-me")
			if err != nil {
				t.Fatal(err)
			}
			if err := h.g.redeemPairing(id, secret, "replace-session", "replace-me", "linux", []string{"echo"}); err != nil {
				t.Fatal(err)
			}
			tc.setupBlock(t, h, "replace-me", agentID)
			_, err = h.g.approvePairing(id, nil)
			if !proto.Is(err, proto.CONFLICT) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("approve error=%v want CONFLICT containing %q", err, tc.want)
			}
			state, err := h.g.pairingState(id)
			if err != nil || state != pairingPending {
				t.Fatalf("failed precondition mutated pairing state=%q err=%v", state, err)
			}
		})
	}
}

func pairingDeviceGrantRows(t *testing.T, h *harness, device string) []string {
	t.Helper()
	rows, err := h.g.db.Query(`SELECT token_id, device, resource FROM token_resources WHERE device = ? ORDER BY token_id, device, resource`, device)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var grants []string
	for rows.Next() {
		var tokenID, grantDevice, resource string
		if err := rows.Scan(&tokenID, &grantDevice, &resource); err != nil {
			t.Fatal(err)
		}
		grants = append(grants, tokenID+"\x00"+grantDevice+"\x00"+resource)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return grants
}
