package gateway

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestPairUnauthenticatedFailureBodiesIdentical(t *testing.T) {
	h := startGateway(t)
	agentID, _ := createAgentID(t, h)
	id, secret, _, err := h.g.createPairing(agentID, 600)
	if err != nil {
		t.Fatal(err)
	}
	missing := pairPOST(t, h, "/v1/pair/redeem", map[string]any{
		"pairing_id": "p_nope", "secret": secret, "session_key": "k",
		"device_name": "d", "platform": "linux", "offered_resources": []string{"echo"},
	})
	wrong := pairPOST(t, h, "/v1/pair/redeem", map[string]any{
		"pairing_id": id, "secret": "nope", "session_key": "k",
		"device_name": "d", "platform": "linux", "offered_resources": []string{"echo"},
	})
	if err := h.g.redeemPairing(id, secret, "sess", "d", "linux", []string{"echo"}); err != nil {
		t.Fatal(err)
	}
	used := pairPOST(t, h, "/v1/pair/redeem", map[string]any{
		"pairing_id": id, "secret": secret, "session_key": "k",
		"device_name": "d", "platform": "linux", "offered_resources": []string{"echo"},
	})
	if !bytes.Equal(missing, wrong) || !bytes.Equal(wrong, used) {
		t.Fatalf("bodies differ:\nmissing=%s\nwrong=%s\nused=%s", missing, wrong, used)
	}
	if !bytes.Contains(missing, []byte(`"error":"PAIRING_REJECTED"`)) {
		t.Fatalf("body=%s", missing)
	}
}

func TestPairRedeemCollectHappyAndAdminJSON(t *testing.T) {
	h := startGateway(t)
	agentID, _ := createAgentID(t, h)
	created := h.do(t, h.admin, "POST", "/v1/admin/pairings", map[string]any{
		"grant_token_id": agentID, "ttl_seconds": 600,
	}, http.StatusOK)
	var cr struct {
		PairingID string `json:"pairing_id"`
		Secret    string `json:"secret"`
		ExpiresAt int64  `json:"expires_at"`
	}
	if err := json.Unmarshal(created, &cr); err != nil || cr.PairingID == "" || cr.Secret == "" || cr.ExpiresAt == 0 {
		t.Fatalf("create: %s err=%v", created, err)
	}
	redeemed := pairPOSTStatus(t, h, "/v1/pair/redeem", map[string]any{
		"pairing_id": cr.PairingID, "secret": cr.Secret, "session_key": "sess",
		"device_name": "box1", "platform": "linux", "offered_resources": []string{"echo", "desktop:agent-desktop"},
	}, http.StatusOK)
	if !bytes.Contains(redeemed, []byte(`"state":"pending"`)) {
		t.Fatalf("redeem=%s", redeemed)
	}
	listed := h.do(t, h.admin, "GET", "/v1/admin/pairings", nil, http.StatusOK)
	if !bytes.Contains(listed, []byte(cr.PairingID)) || bytes.Contains(listed, []byte(cr.Secret)) {
		t.Fatalf("list leaked secret or missed id: %s", listed)
	}
	execDenied := h.do(t, h.admin, "POST", "/v1/admin/pairings/approve", map[string]any{
		"pairing_id": cr.PairingID, "resources": []string{"exec"},
	}, http.StatusBadRequest)
	if !bytes.Contains(execDenied, []byte(proto.BAD_REQUEST)) {
		t.Fatalf("exec: %s", execDenied)
	}
	outside := h.do(t, h.admin, "POST", "/v1/admin/pairings/approve", map[string]any{
		"pairing_id": cr.PairingID, "resources": []string{"not-offered"},
	}, http.StatusBadRequest)
	if !bytes.Contains(outside, []byte(proto.BAD_REQUEST)) {
		t.Fatalf("subset: %s", outside)
	}
	approved := h.do(t, h.admin, "POST", "/v1/admin/pairings/approve", map[string]any{
		"pairing_id": cr.PairingID, "resources": []string{"echo"},
	}, http.StatusOK)
	if !bytes.Contains(approved, []byte(`"state":"approved"`)) {
		t.Fatalf("approve=%s", approved)
	}
	collected := pairPOSTStatus(t, h, "/v1/pair/collect", map[string]any{
		"pairing_id": cr.PairingID, "session_key": "sess",
	}, http.StatusOK)
	var co struct {
		State     string `json:"state"`
		Device    string `json:"device"`
		NodeToken string `json:"node_token"`
	}
	if err := json.Unmarshal(collected, &co); err != nil || co.State != pairingApproved || co.Device != "box1" || co.NodeToken == "" {
		t.Fatalf("collect=%s err=%v", collected, err)
	}
}

func TestPairingApproveConflictReturnsHTTP409(t *testing.T) {
	h := startGateway(t)
	agentID, _ := createAgentID(t, h)
	id, secret, _, err := h.g.createPairing(agentID, 600)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.g.redeemPairing(id, secret, "sess", "duplicate", "linux", []string{"echo"}); err != nil {
		t.Fatal(err)
	}
	_ = h.addDevice(t, "duplicate")

	raw := h.do(t, h.admin, "POST", "/v1/admin/pairings/approve", map[string]any{
		"pairing_id": id, "resources": []string{"echo"},
	}, http.StatusConflict)
	var result struct {
		Code string `json:"error"`
	}
	if err := json.Unmarshal(raw, &result); err != nil || result.Code != proto.CONFLICT {
		t.Fatalf("conflict response=%s code=%q err=%v", raw, result.Code, err)
	}
}

func TestPairingReplaceCreateAndRedeemValidation(t *testing.T) {
	h := startGateway(t)
	agentID, _ := createAgentID(t, h)
	h.addDevice(t, "replace-target")
	created := h.do(t, h.admin, http.MethodPost, "/v1/admin/pairings", map[string]any{
		"grant_token_id": agentID, "replace_device": "replace-target",
	}, http.StatusOK)
	var cr struct {
		PairingID string `json:"pairing_id"`
		Secret    string `json:"secret"`
	}
	if err := json.Unmarshal(created, &cr); err != nil || cr.PairingID == "" || cr.Secret == "" {
		t.Fatalf("create response=%s err=%v", created, err)
	}
	wrong := pairPOSTStatus(t, h, "/v1/pair/redeem", map[string]any{
		"pairing_id": cr.PairingID, "secret": cr.Secret, "session_key": "replace-session",
		"device_name": "other-name", "platform": "linux", "offered_resources": []string{"echo"},
	}, http.StatusBadRequest)
	if !bytes.Contains(wrong, []byte(proto.BAD_REQUEST)) || !bytes.Contains(wrong, []byte("device_name must equal replace_device")) {
		t.Fatalf("mismatched redeem=%s", wrong)
	}
	missing := h.do(t, h.admin, http.MethodPost, "/v1/admin/pairings", map[string]any{
		"grant_token_id": agentID, "replace_device": "absent-device",
	}, http.StatusBadRequest)
	if !bytes.Contains(missing, []byte(proto.BAD_REQUEST)) || !bytes.Contains(missing, []byte("replace_device not found")) {
		t.Fatalf("missing replace device=%s", missing)
	}
}

func TestPairingApproveEmptyResourcesReturnsBadRequest(t *testing.T) {
	h := startGateway(t)
	agentID, _ := createAgentID(t, h)
	created := h.do(t, h.admin, http.MethodPost, "/v1/admin/pairings", map[string]any{
		"grant_token_id": agentID,
	}, http.StatusOK)
	var cr struct {
		PairingID string `json:"pairing_id"`
		Secret    string `json:"secret"`
	}
	if err := json.Unmarshal(created, &cr); err != nil || cr.PairingID == "" || cr.Secret == "" {
		t.Fatalf("create response=%s err=%v", created, err)
	}
	pairPOSTStatus(t, h, "/v1/pair/redeem", map[string]any{
		"pairing_id": cr.PairingID, "secret": cr.Secret, "session_key": "new-device-session",
		"device_name": "new-device", "platform": "linux", "offered_resources": []string{"echo"},
	}, http.StatusOK)
	approved := h.do(t, h.admin, http.MethodPost, "/v1/admin/pairings/approve", map[string]any{
		"pairing_id": cr.PairingID, "resources": []string{},
	}, http.StatusBadRequest)
	if !bytes.Contains(approved, []byte(proto.BAD_REQUEST)) || !bytes.Contains(approved, []byte("resources required for a new device")) {
		t.Fatalf("empty resources approval=%s", approved)
	}
}

func TestPairingReplaceCollectRechecksActiveLeaseWithoutRotatingToken(t *testing.T) {
	h := startGateway(t)
	agentID, _ := createAgentID(t, h)
	const device = "collect-busy"
	oldToken := h.addDevice(t, device)
	var oldTokenID string
	if err := h.g.db.QueryRow(`SELECT node_token_id FROM devices WHERE name = ?`, device).Scan(&oldTokenID); err != nil {
		t.Fatal(err)
	}
	created := h.do(t, h.admin, http.MethodPost, "/v1/admin/pairings", map[string]any{
		"grant_token_id": agentID, "replace_device": device,
	}, http.StatusOK)
	var cr struct {
		PairingID string `json:"pairing_id"`
		Secret    string `json:"secret"`
	}
	if err := json.Unmarshal(created, &cr); err != nil || cr.PairingID == "" || cr.Secret == "" {
		t.Fatalf("create response=%s err=%v", created, err)
	}
	pairPOSTStatus(t, h, "/v1/pair/redeem", map[string]any{
		"pairing_id": cr.PairingID, "secret": cr.Secret, "session_key": "replace-session",
		"device_name": device, "platform": "linux", "offered_resources": []string{"echo"},
	}, http.StatusOK)
	h.do(t, h.admin, http.MethodPost, "/v1/admin/pairings/approve", map[string]any{
		"pairing_id": cr.PairingID, "resources": []string{},
	}, http.StatusOK)
	if _, err := h.g.db.Exec(`INSERT INTO leases(id, device, holder_token_id, ttl_seconds, created_at, expires_at) VALUES (?, ?, ?, ?, ?, ?)`,
		"collect-busy-lease", device, agentID, 60, 1, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.db.Exec(`INSERT INTO lease_resources(lease_id, device, resource) VALUES (?, ?, ?)`, "collect-busy-lease", device, "echo"); err != nil {
		t.Fatal(err)
	}
	collected := pairPOSTStatus(t, h, "/v1/pair/collect", map[string]any{
		"pairing_id": cr.PairingID, "session_key": "replace-session",
	}, http.StatusConflict)
	if !bytes.Contains(collected, []byte(proto.CONFLICT)) || !bytes.Contains(collected, []byte("replace device has active or pending-reclaim lease")) {
		t.Fatalf("busy collect=%s", collected)
	}
	var currentTokenID string
	if err := h.g.db.QueryRow(`SELECT node_token_id FROM devices WHERE name = ?`, device).Scan(&currentTokenID); err != nil || currentTokenID != oldTokenID {
		t.Fatalf("device token changed: current=%q original=%q err=%v", currentTokenID, oldTokenID, err)
	}
	if _, err := h.g.lookupToken(oldToken); err != nil {
		t.Fatalf("old token was revoked despite failed collect: %v", err)
	}
	state, err := h.g.pairingState(cr.PairingID)
	if err != nil || state != pairingApproved {
		t.Fatalf("pairing state=%q err=%v", state, err)
	}
}

func TestTokenGrantRouteAppendsAndRejectsWildcard(t *testing.T) {
	h := startGateway(t)
	agentID, _ := createAgentID(t, h)
	h.addDevice(t, "mac1")
	h.do(t, h.admin, "POST", "/v1/admin/tokens/grant", map[string]any{
		"token_id": agentID, "resources": []string{"mac1:echo"},
	}, http.StatusOK)
	n, err := h.g.pairingGrantCount(agentID, "mac1", "echo")
	if err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	raw := h.do(t, h.admin, "POST", "/v1/admin/tokens/grant", map[string]any{
		"token_id": agentID, "resources": []string{"*:echo"},
	}, http.StatusBadRequest)
	if !bytes.Contains(raw, []byte(proto.BAD_REQUEST)) {
		t.Fatalf("wildcard: %s", raw)
	}
}

func pairPOST(t *testing.T, h *harness, path string, in any) []byte {
	t.Helper()
	return pairPOSTStatus(t, h, path, in, http.StatusBadRequest)
}

func pairPOSTStatus(t *testing.T, h *harness, path string, in any, want int) []byte {
	t.Helper()
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest("POST", h.url+path, bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := ioReadAll(resp)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != want {
		t.Fatalf("%s status=%d want=%d body=%s", path, resp.StatusCode, want, raw)
	}
	return raw
}
