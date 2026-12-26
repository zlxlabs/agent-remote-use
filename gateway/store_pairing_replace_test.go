package gateway

import (
	"database/sql"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestPairingReplacementApprovalReportsGrantDiffWithoutChangingGrants(t *testing.T) {
	t.Parallel()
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
	if _, err := h.g.lookupToken(oldToken); err != nil {
		t.Fatalf("old node token must remain valid until replacement hello: %v", err)
	}
}

func TestPairingReplacementApproveRejectsNonemptyResources(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
				if err := h.g.grantExactResources(agentID, []resourceGrant{{device: device, resource: "echo"}}); err != nil {
					t.Fatal(err)
				}
				now := h.g.clock.Now().UTC()
				l := lease.Acquire(now, "replace-lease", device, agentID, []string{"echo"}, time.Minute)
				if err := h.g.insertLease(l); err != nil {
					t.Fatal(err)
				}
				// 使用生产回收写端：持有者已结束，资源占用尚未释放。
				at := now.Add(time.Second)
				if err := h.g.updateReclaim(lease.MarkReclaimPending(at, l, proto.ReclaimRelease)); err != nil {
					t.Fatal(err)
				}
				var ended, pending, holderReleased, occupancyReleased sql.NullInt64
				if err := h.g.db.QueryRow(`SELECT l.released_at, l.reclaim_pending_at, r.holder_released_at, r.released_at
					FROM leases l JOIN lease_resources r ON r.lease_id = l.id WHERE l.id = ? AND r.resource = 'echo'`, l.ID).
					Scan(&ended, &pending, &holderReleased, &occupancyReleased); err != nil {
					t.Fatal(err)
				}
				want := sql.NullInt64{Int64: at.Unix(), Valid: true}
				if ended != want || pending != want || holderReleased != want || occupancyReleased.Valid {
					t.Fatalf("not a production pending-reclaim lease: %v %v %v %v", ended, pending, holderReleased, occupancyReleased)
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

func TestPairingReplacementApprovalRejectsRevokedGrantToken(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	const device = "replace-me"
	agentID, _ := createAgentID(t, h)
	oldToken := h.addDevice(t, device)
	if err := h.g.grantExactResources(agentID, []resourceGrant{{device: device, resource: "echo"}}); err != nil {
		t.Fatal(err)
	}
	id, secret, _, err := h.g.createPairingWithReplace(agentID, 600, device)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.g.redeemPairing(id, secret, "replace-session", device, "linux", []string{"echo"}); err != nil {
		t.Fatal(err)
	}
	h.do(t, h.admin, http.MethodPost, "/v1/admin/tokens/revoke", map[string]string{"id": agentID}, http.StatusOK)
	before, err := scanPairing(h.g.db.QueryRow(`SELECT `+pairingColumns+` FROM pairings WHERE id = ?`, id))
	if err != nil || before.State != pairingPending {
		t.Fatalf("expected pending pairing before approval: %v", err)
	}
	grants := pairingDeviceGrantRows(t, h, device)
	oldID, err := h.g.lookupToken(oldToken)
	if err != nil {
		t.Fatal(err)
	}

	raw := h.do(t, h.admin, http.MethodPost, "/v1/admin/pairings/approve", map[string]string{"pairing_id": id}, http.StatusBadRequest)
	if !strings.Contains(string(raw), "grant token is not an active agent token") {
		t.Fatalf("approve did not reject the revoked grant token: %s", raw)
	}
	after, err := scanPairing(h.g.db.QueryRow(`SELECT `+pairingColumns+` FROM pairings WHERE id = ?`, id))
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatalf("failed approval changed pending pairing: %v", err)
	}
	if got := pairingDeviceGrantRows(t, h, device); !reflect.DeepEqual(grants, got) {
		t.Fatalf("failed approval changed grants: before=%q after=%q", grants, got)
	}
	if current, err := h.g.nodeTokenCurrent(oldID.tokenID, device); err != nil || !current {
		t.Fatalf("failed approval changed old credential: current=%v err=%v", current, err)
	}
	var tokens int
	if err := h.g.db.QueryRow(`SELECT COUNT(*) FROM tokens WHERE device = ?`, device).Scan(&tokens); err != nil || tokens != 1 {
		t.Fatalf("failed approval changed token rows: count=%d err=%v", tokens, err)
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

// B4：stageReplacementNodeToken 对 node_token_id 为空的设备返回领域错误，
// 不签发候选令牌，也不把空串写进 replaces_node_token_id（那会撞 0408 外键）。
func TestStageReplacementNodeTokenRejectsEmptyCurrentToken(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	tx, err := h.g.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := insertDeviceRow(tx, "never-collected", "", 1); err != nil {
		t.Fatal(err)
	}
	p := &pairingRow{ID: "p_stage_unit", Device: sql.NullString{String: "never-collected", Valid: true}}
	_, _, err = stageReplacementNodeToken(tx, p, 2)
	if !proto.Is(err, proto.CONFLICT) || !strings.Contains(err.Error(), "replace device has no current node token") {
		t.Fatalf("stage error=%v; want CONFLICT with no-current-token reason", err)
	}
	var tokens int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM tokens WHERE device = 'never-collected'`).Scan(&tokens); err != nil {
		t.Fatal(err)
	}
	if tokens != 0 {
		t.Fatalf("staged %d token rows despite rejection; want none", tokens)
	}
}
