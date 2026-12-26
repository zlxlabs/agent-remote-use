package gateway

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestDeviceRemovePersistsPairingRejectionAndClearsSessionKey(t *testing.T) {
	t.Parallel()
	h := startGatewayClock(t, newStepClock())
	const device = "remove-paired-device"
	id, oldKey := redeemDeviceRemovalPairing(t, h, createDeviceRemovalAgent(t, h), device, "")
	approveDeviceRemovalPairing(t, h, id, []string{"echo"})

	// 阳性对照：相同的错误会话密钥在作废前会计数。
	const wrongKey = "wrong-session-key"
	assertDeviceRemovalCollectRejected(t, h, id, wrongKey)
	before := readDeviceRemovalPairing(t, h, id)
	if before.state != "approved" || !before.sessionHash.Valid || before.sessionHash.String == "" || before.failures != 1 {
		t.Fatalf("before removal: state=%q hash present=%t failures=%d; want approved, nonempty hash, 1 failure",
			before.state, before.sessionHash.Valid && before.sessionHash.String != "", before.failures)
	}

	h.do(t, h.admin, http.MethodPost, "/v1/admin/devices/remove", map[string]string{"name": device}, http.StatusOK)
	assertRevoked := func(after deviceRemovalPairingRow) {
		t.Helper()
		if after.state != "rejected" || after.sessionHash.Valid || after.failures != before.failures {
			t.Fatalf("after removal: state=%q hash IS NULL=%t failures=%d; want rejected, NULL, %d failures",
				after.state, !after.sessionHash.Valid, after.failures, before.failures)
		}
	}
	assertRevoked(readDeviceRemovalPairing(t, h, id))
	assertDeviceRemovalCollectRejected(t, h, id, oldKey)
	assertRevoked(readDeviceRemovalPairing(t, h, id))
	assertDeviceRemovalCollectRejected(t, h, id, wrongKey)
	assertRevoked(readDeviceRemovalPairing(t, h, id))
}

func TestDeviceRemoveOnlyRevokesApprovedPairingsForTargetDevice(t *testing.T) {
	t.Parallel()
	clock := newStepClock()
	h := startGatewayClock(t, clock)
	agentID := createDeviceRemovalAgent(t, h)
	const removedDevice, keptDevice = "remove-pairing-target", "keep-pairing-target"

	// B4 起替换配对批准要求目标设备已有当前节点令牌：先给 removedDevice 直发
	// 令牌，两条替换配对（过期控制行与待回收的 approved 行）才有可替换对象。
	// pending 只有 device_name；另外通过真实过期路径留下同设备且非 approved 的行，
	// 确保仅丢失 state 谓词时（device 谓词仍在）也有一行会被错误改写。
	h.addDevice(t, removedDevice)
	expiredID, expiredKey := redeemDeviceRemovalPairing(t, h, agentID, removedDevice, removedDevice)
	approveDeviceRemovalPairing(t, h, expiredID, nil)
	clock.Add(30 * time.Minute)
	assertDeviceRemovalCollectRejected(t, h, expiredID, expiredKey)

	removedID, _ := redeemDeviceRemovalPairing(t, h, agentID, removedDevice, removedDevice)
	approveDeviceRemovalPairing(t, h, removedID, nil)
	keptID, keptKey := redeemDeviceRemovalPairing(t, h, agentID, keptDevice, "")
	approveDeviceRemovalPairing(t, h, keptID, []string{"echo"})
	pendingID, _ := redeemDeviceRemovalPairing(t, h, agentID, removedDevice, "")

	controls := []struct {
		id, state string
		device    sql.NullString
		before    deviceRemovalPairingRow
	}{
		{id: keptID, state: "approved", device: sql.NullString{String: keptDevice, Valid: true}},
		{id: pendingID, state: "pending"},
		{id: expiredID, state: "expired", device: sql.NullString{String: removedDevice, Valid: true}},
	}
	for i := range controls {
		c := &controls[i]
		c.before = readDeviceRemovalPairing(t, h, c.id)
		if c.before.state != c.state || c.before.device != c.device || !c.before.sessionHash.Valid || c.before.sessionHash.String == "" {
			t.Fatalf("%s control before removal: state=%q device=%v hash present=%t; want %q, %v, nonempty hash",
				c.id, c.before.state, c.before.device, c.before.sessionHash.Valid && c.before.sessionHash.String != "", c.state, c.device)
		}
	}

	h.do(t, h.admin, http.MethodPost, "/v1/admin/devices/remove", map[string]string{"name": removedDevice}, http.StatusOK)
	if got := readDeviceRemovalPairing(t, h, removedID).state; got != "rejected" {
		t.Fatalf("target pairing state=%q; want rejected", got)
	}
	for _, c := range controls {
		if got := readDeviceRemovalPairing(t, h, c.id); got != c.before {
			t.Errorf("%s control changed: state %q -> %q, device %v -> %v, hash changed=%t, failures %d -> %d",
				c.state, c.before.state, got.state, c.before.device, got.device, c.before.sessionHash != got.sessionHash, c.before.failures, got.failures)
		}
	}

	raw := pairPOSTStatus(t, h, "/v1/pair/collect", map[string]string{"pairing_id": keptID, "session_key": keptKey}, http.StatusOK)
	var result struct {
		State     string `json:"state"`
		Device    string `json:"device"`
		NodeToken string `json:"node_token"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		t.Fatal(err)
	}
	if result.State != "approved" || result.Device != keptDevice || result.NodeToken == "" {
		t.Fatalf("collect kept device: state=%q device=%q token present=%t; want approved, %q, nonempty token",
			result.State, result.Device, result.NodeToken != "", keptDevice)
	}
}

func createDeviceRemovalAgent(t *testing.T, h *harness) string {
	t.Helper()
	raw := h.do(t, h.admin, http.MethodPost, "/v1/admin/tokens", map[string]string{"kind": proto.KindAgent, "user": "pairing-test"}, http.StatusOK)
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &created); err != nil || created.ID == "" {
		t.Fatalf("create agent: ID present=%t err=%v", created.ID != "", err)
	}
	return created.ID
}

func redeemDeviceRemovalPairing(t *testing.T, h *harness, agentID, device, replaceDevice string) (id, sessionKey string) {
	t.Helper()
	raw := h.do(t, h.admin, http.MethodPost, "/v1/admin/pairings", map[string]string{
		"grant_token_id": agentID, "replace_device": replaceDevice,
	}, http.StatusOK)
	var created struct {
		ID     string `json:"pairing_id"`
		Secret string `json:"secret"`
	}
	if err := json.Unmarshal(raw, &created); err != nil || created.ID == "" || created.Secret == "" {
		t.Fatalf("create pairing: ID present=%t secret present=%t err=%v", created.ID != "", created.Secret != "", err)
	}
	sessionKey = "session-" + created.ID
	pairPOSTStatus(t, h, "/v1/pair/redeem", map[string]any{
		"pairing_id": created.ID, "secret": created.Secret, "session_key": sessionKey,
		"device_name": device, "platform": "linux", "offered_resources": []string{"echo"},
	}, http.StatusOK)
	return created.ID, sessionKey
}

func approveDeviceRemovalPairing(t *testing.T, h *harness, id string, resources []string) {
	t.Helper()
	h.do(t, h.admin, http.MethodPost, "/v1/admin/pairings/approve", map[string]any{
		"pairing_id": id, "resources": resources,
	}, http.StatusOK)
}

func assertDeviceRemovalCollectRejected(t *testing.T, h *harness, id, key string) {
	t.Helper()
	raw := pairPOSTStatus(t, h, "/v1/pair/collect", map[string]string{"pairing_id": id, "session_key": key}, http.StatusBadRequest)
	if got := errCode(t, raw); got != proto.PAIRING_REJECTED {
		t.Fatalf("collect error=%q; want %s", got, proto.PAIRING_REJECTED)
	}
}

type deviceRemovalPairingRow struct {
	state       string
	device      sql.NullString
	sessionHash sql.NullString
	failures    int
}

func readDeviceRemovalPairing(t *testing.T, h *harness, id string) deviceRemovalPairingRow {
	t.Helper()
	var row deviceRemovalPairingRow
	if err := h.g.db.QueryRow(`SELECT state, device, session_key_hash, failures FROM pairings WHERE id = ?`, id).
		Scan(&row.state, &row.device, &row.sessionHash, &row.failures); err != nil {
		t.Fatal(err)
	}
	return row
}
