package gateway

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestNodeLeaveRemovesDeviceAndAllAgentGrantsOverHTTP(t *testing.T) {
	h := startGateway(t)
	nodeToken := h.addDevice(t, "leave-device")
	agent := h.createAgent(t, "leave-device:echo", "leave-device:desktop:agent-desktop")
	h.do(t, agent, http.MethodPost, "/v1/node/leave", map[string]string{}, http.StatusUnauthorized)
	h.do(t, nodeToken, http.MethodPost, "/v1/admin/devices/remove", map[string]string{"name": "leave-device"}, http.StatusUnauthorized)
	nodeID, err := h.g.lookupToken(nodeToken)
	if err != nil {
		t.Fatal(err)
	}

	h.do(t, nodeToken, http.MethodPost, "/v1/node/leave", map[string]string{}, http.StatusOK)
	if _, err := h.g.getDevice("leave-device"); !proto.Is(err, proto.NO_MATCH) {
		t.Fatalf("removed device lookup err=%v", err)
	}
	var revoked sql.NullInt64
	if err := h.g.db.QueryRow(`SELECT revoked_at FROM tokens WHERE id = ?`, nodeID.tokenID).Scan(&revoked); err != nil || !revoked.Valid {
		t.Fatalf("node token revoked=%v err=%v", revoked, err)
	}
	var grants int
	if err := h.g.db.QueryRow(`SELECT COUNT(1) FROM token_resources WHERE device = ?`, "leave-device").Scan(&grants); err != nil || grants != 0 {
		t.Fatalf("remaining grants=%d err=%v", grants, err)
	}
	status := h.do(t, agent, http.MethodGet, "/v1/status", nil, http.StatusOK)
	var statusBody struct {
		Devices []map[string]any `json:"devices"`
	}
	if err := json.Unmarshal(status, &statusBody); err != nil {
		t.Fatal(err)
	}
	if len(statusBody.Devices) != 0 {
		t.Fatalf("removed device remains in status: %s", status)
	}
	if _, err := h.g.lookupToken(nodeToken); !proto.Is(err, proto.UNAUTHORIZED) {
		t.Fatalf("old node token lookup err=%v", err)
	}
	// 同名设备可重新注册，旧授权不随设备名复活。
	newNodeToken := h.addDevice(t, "leave-device")
	if newNodeToken == nodeToken {
		t.Fatal("rejoined device reused its old node token")
	}
	if _, err := h.g.lookupToken(newNodeToken); err != nil {
		t.Fatalf("new node token rejected: %v", err)
	}
	if err := h.g.db.QueryRow(`SELECT COUNT(1) FROM token_resources WHERE token_id = ? AND device = ?`, nodeID.tokenID, "leave-device").Scan(&grants); err != nil || grants != 0 {
		t.Fatalf("old grants revived=%d err=%v", grants, err)
	}
}

func TestDeviceRemoveRejectsActiveLeaseWithoutPartialChanges(t *testing.T) {
	h := startGateway(t)
	nodeToken := h.addDevice(t, "held-device")
	agent := h.createAgent(t, "held-device:echo")
	nodeID, err := h.g.lookupToken(nodeToken)
	if err != nil {
		t.Fatal(err)
	}
	agentID, err := h.g.lookupToken(agent)
	if err != nil {
		t.Fatal(err)
	}
	now := h.g.clock.Now().Unix()
	if _, err := h.g.db.Exec(`INSERT INTO leases(id, device, holder_token_id, ttl_seconds, created_at, expires_at, holder_label)
		VALUES ('leave-held-lease', 'held-device', ?, 60, ?, ?, 'visible-holder')`, agentID.tokenID, now, now+60); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.db.Exec(`INSERT INTO lease_resources(lease_id, device, resource) VALUES ('leave-held-lease', 'held-device', 'echo')`); err != nil {
		t.Fatal(err)
	}
	body := h.do(t, nodeToken, http.MethodPost, "/v1/node/leave", map[string]string{}, http.StatusConflict)
	if !strings.Contains(string(body), "visible-holder") {
		t.Fatalf("conflict did not identify holder: %s", body)
	}
	if _, err := h.g.getDevice("held-device"); err != nil {
		t.Fatalf("device removed despite active lease: %v", err)
	}
	var revoked sql.NullInt64
	if err := h.g.db.QueryRow(`SELECT revoked_at FROM tokens WHERE id = ?`, nodeID.tokenID).Scan(&revoked); err != nil || revoked.Valid {
		t.Fatalf("node token partially revoked=%v err=%v", revoked, err)
	}
	var grants int
	if err := h.g.db.QueryRow(`SELECT COUNT(1) FROM token_resources WHERE device = ?`, "held-device").Scan(&grants); err != nil || grants != 1 {
		t.Fatalf("grants changed despite conflict=%d err=%v", grants, err)
	}
}

func TestDeviceRemoveSettlesOnlyItsUnfinishedCalls(t *testing.T) {
	h := startGateway(t)
	h.addDevice(t, "mac1")
	agent := h.createAgent(t, "mac1:echo")
	token, err := h.g.lookupToken(agent)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct{ id, device, status, want string }{
		{"c_running", "mac1", proto.CallRunning, proto.LOST},
		{"c_unknown", "mac1", proto.CallUnknown, proto.LOST},
		{"c_succeeded", "mac1", proto.CallSucceeded, proto.CallSucceeded},
		{"c_other_device", "mac2", proto.CallRunning, proto.CallRunning},
	}
	for _, tc := range cases {
		if err := h.g.insertCall(callRow{TokenID: token.tokenID, CallID: tc.id, DispatchID: "d_" + tc.id,
			LeaseID: "L1", Device: tc.device, Resource: "echo", Tool: "echo", Params: "{}", Status: tc.status,
		}); err != nil {
			t.Fatal(err)
		}
	}
	h.do(t, h.admin, http.MethodPost, "/v1/admin/devices/remove", map[string]string{"name": "mac1"}, http.StatusOK)
	for _, tc := range cases {
		callStatusIs(t, h, h.admin, tc.id, tc.want)
	}
}

func TestAdminDeviceRemoveUsesSameRemovalPath(t *testing.T) {
	h := startGateway(t)
	nodeToken := h.addDevice(t, "admin-remove")
	h.createAgent(t, "admin-remove:echo")
	h.do(t, h.admin, http.MethodPost, "/v1/admin/devices/remove", map[string]string{"name": "admin-remove"}, http.StatusOK)
	if _, err := h.g.getDevice("admin-remove"); !proto.Is(err, proto.NO_MATCH) {
		t.Fatalf("admin remove did not remove device: %v", err)
	}
	if _, err := h.g.lookupToken(nodeToken); !proto.Is(err, proto.UNAUTHORIZED) {
		t.Fatalf("admin remove did not revoke node token: %v", err)
	}
}
