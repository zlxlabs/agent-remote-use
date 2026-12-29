package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"io/fs"
	"net/http"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func statusResourceJSON(t *testing.T, raw []byte, device, resource string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode status %s: %v", raw, err)
	}
	devices, _ := out["devices"].([]any)
	for _, d := range devices {
		dm, _ := d.(map[string]any)
		if dm["name"] != device {
			continue
		}
		resources, _ := dm["resources"].([]any)
		for _, r := range resources {
			rm, _ := r.(map[string]any)
			if rm["resource"] == resource {
				return rm
			}
		}
		t.Fatalf("resource %s/%s missing in %s", device, resource, raw)
	}
	t.Fatalf("device %s missing in %s", device, raw)
	return nil
}

func TestStatusProjectsFiveResourceStatesWithBootReadiness(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	const device, boot = "mac1", "projection-boot"
	const draining, quarantined = "browser:webbridge:work", "desktop:cua"
	_, reply := dialReadinessBoot(t, h, h.addDevice(t, device), proto.WSMessage{
		Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: device, BootID: boot, InflightDispatchIDs: []string{},
		ResourceAdapters: map[string]string{"echo": "echo", "exec": "exec", "fs": "fs", draining: "webbridge", quarantined: "cua"},
		ResourceReadiness: []proto.ResourceReadiness{
			{Resource: "echo", Reason: "echo probe failed", Seq: 1},
			{Resource: draining, Reason: "browser probe failed", Seq: 1},
			{Resource: quarantined, Reason: "desktop probe failed", Seq: 1},
		},
	})
	if !slices.Equal(reply.ResourceReadiness, []proto.ResourceReadiness{{Resource: draining}, {Resource: quarantined}, {Resource: "echo"}}) {
		t.Fatalf("hello_ok readiness=%+v, want all three accepted boot faults", reply.ResourceReadiness)
	}
	agent := h.createAgent(t, "mac1:echo", "mac1:exec")
	id := leaseRawID(leaseIDFrom(t, acquireBody(t, h, agent, map[string]any{"device": device, "resource": "exec"}, http.StatusOK)))
	if err := h.g.setResourceState(device, draining, lease.StateDraining); err != nil {
		t.Fatal(err)
	}
	if err := h.g.writeQuarantined(device, quarantined, quarantineReclaimFailed, "", "cleanup failed", false); err != nil {
		t.Fatal(err)
	}
	if err := h.g.setResourceState(device, "echo", lease.StateAvailable); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.applyResourceReadiness(device, boot, []proto.ResourceReadiness{
		{Resource: draining, Ready: true, Seq: 2}, {Resource: quarantined, Reason: "late telemetry", Seq: 2},
	}); err != nil {
		t.Fatal(err)
	}
	assertBootFault(t, h, device, quarantined, boot, "desktop probe failed")
	raw := h.do(t, h.admin, "GET", "/v1/status", nil, http.StatusOK)
	for resource, state := range map[string]string{
		"echo": lease.StateToolUnavail, "exec": statusStateHeld, "fs": lease.StateAvailable,
		draining: lease.StateDraining, quarantined: lease.StateQuarantined,
	} {
		if row := statusResourceJSON(t, raw, device, resource); row["state"] != state {
			t.Errorf("status %s=%v; want %s", resource, row, state)
		}
	}
	if row := statusResourceJSON(t, raw, device, "exec"); row["lease_id"] != id {
		t.Errorf("held exec=%v; want lease %s", row, id)
	}
	if row := statusResourceJSON(t, raw, device, "echo"); row["reason"] != "echo probe failed" {
		t.Errorf("boot fault reason=%v", row)
	}
	if row := statusResourceJSON(t, raw, device, quarantined); row["reason"] != quarantineReclaimFailed || row["detail"] != "cleanup failed" {
		t.Errorf("persistent quarantine was masked: %v", row)
	}
	var since int64
	if err := h.g.db.QueryRow(`SELECT since FROM resource_readiness WHERE device = ? AND resource = 'echo'`, device).Scan(&since); err != nil {
		t.Fatal(err)
	}
	rows, err := h.g.loadResourceStateRows()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 || rows[2].Resource != "echo" || since == 0 || rows[2].Since != since {
		t.Fatalf("projection lost or duplicated state rows: %+v, echo since=%d", rows, since)
	}
	if raw := acquireBody(t, h, agent, map[string]any{"device": device, "resource": "echo"}, http.StatusServiceUnavailable); errCode(t, raw) != proto.DEVICE_UNAVAILABLE {
		t.Fatalf("boot fault did not block acquire: %s", raw)
	}
	seedReclaimID(t, h, device, "rcl_clear", quarantined)
	h.g.applyReclaimResult(proto.WSMessage{
		Type: proto.WSReclaimResult, Device: device, BootID: boot, Op: "clear", Status: proto.ReclaimOK,
		ReclaimID: "rcl_clear", Resources: []string{quarantined},
		ResourceVerdicts: []proto.ResourceVerdict{{Resource: quarantined, Clean: proto.CleanProven, Ready: true, Seq: 2}},
	})
	raw = h.do(t, h.admin, "GET", "/v1/status", nil, http.StatusOK)
	if row := statusResourceJSON(t, raw, device, quarantined); row["state"] != lease.StateAvailable {
		t.Fatalf("verified clear exposed a superseded boot fault: %v", row)
	}
}

func TestStatusHeldFieldsAdminVsAgent(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	h.addDevice(t, "mac1")
	setOnline(t, h, "mac1")
	h.declareResources(t, "mac1", "echo")
	agentA := h.createAgent(t, "mac1:echo")
	agentB := h.createAgent(t, "mac1:echo")
	idA, err := h.g.lookupToken(agentA)
	if err != nil {
		t.Fatal(err)
	}
	leaseID := leaseIDFrom(t, acquireBody(t, h, agentA, map[string]any{
		"device": "mac1", "resource": "echo",
	}, http.StatusOK))
	l, err := h.g.getLease(leaseRawID(leaseID))
	if err != nil {
		t.Fatal(err)
	}

	adminRaw := h.do(t, h.admin, "GET", "/v1/status", nil, http.StatusOK)
	row := statusResourceJSON(t, adminRaw, "mac1", "echo")
	if row["state"] != statusStateHeld {
		t.Fatalf("admin state=%v want held; body=%s", row["state"], adminRaw)
	}
	if row["lease_id"] != leaseRawID(leaseID) {
		t.Fatalf("admin lease_id=%v want %s", row["lease_id"], leaseID)
	}
	if int64(row["expires_at"].(float64)) != l.ExpiresAt.Unix() {
		t.Fatalf("admin expires_at=%v want %d", row["expires_at"], l.ExpiresAt.Unix())
	}
	if row["holder_user"] != "u1" {
		t.Fatalf("admin holder_user=%v want u1", row["holder_user"])
	}
	if row["holder_token_id"] != idA.tokenID {
		t.Fatalf("admin holder_token_id=%v want %s", row["holder_token_id"], idA.tokenID)
	}

	agentRaw := h.do(t, agentB, "GET", "/v1/status", nil, http.StatusOK)
	rowB := statusResourceJSON(t, agentRaw, "mac1", "echo")
	if rowB["state"] != statusStateHeld || rowB["lease_id"] != leaseRawID(leaseID) {
		t.Fatalf("agent row=%v body=%s", rowB, agentRaw)
	}
	if _, ok := rowB["expires_at"]; !ok {
		t.Fatalf("agent missing expires_at: %s", agentRaw)
	}
	if _, ok := rowB["holder_user"]; ok {
		t.Fatalf("agent must omit holder_user, row=%v", rowB)
	}
	if _, ok := rowB["holder_token_id"]; ok {
		t.Fatalf("agent must omit holder_token_id, row=%v", rowB)
	}
}

func TestStatusListsDeclaredResourcesAvailableHeldAndNotOffline(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	nodeToken := h.addDevice(t, "mac1")
	node := dialStatusNode(t, h, "mac1", nodeToken, "boot_status", map[string]string{
		"echo": "echo",
		"exec": "exec",
	})

	availableRaw := h.do(t, h.admin, "GET", "/v1/status", nil, http.StatusOK)
	var available struct {
		Devices []struct {
			Name      string `json:"name"`
			Resources []struct {
				Resource string `json:"resource"`
				State    string `json:"state"`
			} `json:"resources"`
		} `json:"devices"`
	}
	if err := json.Unmarshal(availableRaw, &available); err != nil {
		t.Fatal(err)
	}
	if len(available.Devices) != 1 || available.Devices[0].Name != "mac1" {
		t.Fatalf("online status devices=%+v body=%s", available.Devices, availableRaw)
	}
	resources := available.Devices[0].Resources
	if len(resources) != 2 || resources[0].Resource != "echo" || resources[0].State != lease.StateAvailable ||
		resources[1].Resource != "exec" || resources[1].State != lease.StateAvailable {
		t.Fatalf("declared resources=%+v want sorted echo/exec available; body=%s", resources, availableRaw)
	}

	agent := h.createAgent(t, "mac1:echo")
	acquireBody(t, h, agent, map[string]any{"device": "mac1", "resource": "echo"}, http.StatusOK)
	heldRaw := h.do(t, h.admin, "GET", "/v1/status", nil, http.StatusOK)
	held := statusResourceJSON(t, heldRaw, "mac1", "echo")
	if held["state"] != statusStateHeld {
		t.Fatalf("held resource state=%v body=%s", held["state"], heldRaw)
	}

	_ = node.conn.Close(websocket.StatusGoingAway, "offline")
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOffline)
	offlineRaw := h.do(t, h.admin, "GET", "/v1/status", nil, http.StatusOK)
	if got := statusResourceJSON(t, offlineRaw, "mac1", "echo")["state"]; got != statusStateHeld {
		t.Fatalf("offline held resource state=%v body=%s", got, offlineRaw)
	}
	var offline struct {
		Devices []struct {
			Name      string `json:"name"`
			Resources []struct {
				Resource string `json:"resource"`
			} `json:"resources"`
		} `json:"devices"`
	}
	if err := json.Unmarshal(offlineRaw, &offline); err != nil {
		t.Fatal(err)
	}
	for _, device := range offline.Devices {
		for _, resource := range device.Resources {
			if device.Name == "mac1" && resource.Resource == "exec" {
				t.Fatalf("offline declared resource was supplemented: body=%s", offlineRaw)
			}
		}
	}
}

func TestStatusDesktopReadinessMatchesAcquireAvailability(t *testing.T) {
	t.Parallel()
	resources := map[string]string{
		"desktop:agent-desktop": "desktop",
		"desktop:cua":           "cua",
		"browser:ego:x":         "ego",
		"exec":                  "exec",
		"fs":                    "fs",
		"android-phone":         "agentdevice",
	}
	for _, reason := range []string{"desktop permission not granted", "desktop binary unavailable"} {
		t.Run(reason, func(t *testing.T) {
			h := startGateway(t)
			nodeToken := h.addDevice(t, "mac1")
			dialStatusNode(t, h, "mac1", nodeToken, "boot_desktop_readiness", resources)
			waitStatus(t, h, h.admin, "mac1", proto.DeviceOnline)
			if err := reportDeviceStatus(h.g, "mac1", proto.DeviceOnline, "", proto.ResourceReadiness{Resource: lease.ResourceDesktop, Seq: 1, Reason: reason}); err != nil {
				t.Fatal(err)
			}

			agent := h.createAgent(t,
				"mac1:desktop:agent-desktop", "mac1:desktop:cua", "mac1:browser:ego:x", "mac1:exec", "mac1:fs", "mac1:android-phone")
			raw := h.do(t, h.admin, http.MethodGet, "/v1/status", nil, http.StatusOK)
			var response struct {
				Devices []struct {
					Name      string `json:"name"`
					Status    string `json:"status"`
					Resources []struct {
						Resource string `json:"resource"`
						State    string `json:"state"`
						Reason   string `json:"reason"`
					} `json:"resources"`
				} `json:"devices"`
			}
			if err := json.Unmarshal(raw, &response); err != nil {
				t.Fatal(err)
			}
			if len(response.Devices) != 1 || response.Devices[0].Name != "mac1" || response.Devices[0].Status != proto.DeviceOnline {
				t.Fatalf("status devices=%+v body=%s", response.Devices, raw)
			}
			gotResources := response.Devices[0].Resources
			if len(gotResources) != len(resources) {
				t.Fatalf("status resources=%+v want all declared resources; body=%s", gotResources, raw)
			}
			wantAvailable := map[string]bool{
				"desktop:agent-desktop": false,
				"desktop:cua":           true,
				"browser:ego:x":         true,
				"exec":                  true, "fs": true, "android-phone": true,
			}
			seenResources := make(map[string]bool, len(gotResources))
			for _, row := range gotResources {
				wantOK, exists := wantAvailable[row.Resource]
				if !exists || seenResources[row.Resource] {
					t.Fatalf("unexpected or duplicate status resource %q; body=%s", row.Resource, raw)
				}
				seenResources[row.Resource] = true
				if wantOK {
					if row.State != lease.StateAvailable || row.Reason != "" {
						t.Errorf("status %s={state:%q reason:%q}, want available without reason", row.Resource, row.State, row.Reason)
					}
				} else if row.State != lease.StateToolUnavail || row.Reason != reason {
					t.Errorf("status %s={state:%q reason:%q}, want tool_unavailable reason=%q", row.Resource, row.State, row.Reason, reason)
				}
			}
			for resource := range wantAvailable {
				if !seenResources[resource] {
					t.Errorf("status missing declared resource %q; body=%s", resource, raw)
				}
			}

			acquireCases := []struct {
				resource string
				wants    []string
				wantOK   bool
			}{
				{resource: "desktop:agent-desktop"},
				{resource: "exec", wants: []string{"exec", "desktop:cua"}, wantOK: true},
				{resource: "exec", wantOK: true},
				{resource: "fs", wantOK: true},
				{resource: "android-phone", wantOK: true},
				{resource: "desktop:cua", wants: []string{"desktop:cua"}, wantOK: true},
				{resource: "browser:ego:x", wants: []string{"browser:ego:x"}, wantOK: true},
			}
			for _, tc := range acquireCases {
				wants := tc.wants
				if wants == nil {
					wants = []string{tc.resource}
				}
				wantStatus := http.StatusServiceUnavailable
				if tc.wantOK {
					wantStatus = http.StatusOK
				}
				acquire := acquireBody(t, h, agent, map[string]any{
					"holder": "status-equivalence", "device": "mac1", "resources": wants,
				}, wantStatus)
				if tc.wantOK {
					leaseID := leaseRawID(leaseIDFrom(t, acquire))
					now := h.g.clock.Now().Unix()
					if _, err := h.g.db.Exec(`UPDATE lease_resources SET released_at = ? WHERE lease_id = ?`, now, leaseID); err != nil {
						t.Fatal(err)
					}
					if _, err := h.g.db.Exec(`UPDATE leases SET released_at = ? WHERE id = ?`, now, leaseID); err != nil {
						t.Fatal(err)
					}
				} else if code := errCode(t, acquire); code != proto.DEVICE_UNAVAILABLE {
					t.Errorf("acquire %s error=%s want %s body=%s", tc.resource, code, proto.DEVICE_UNAVAILABLE, acquire)
				}
			}
		})
	}
}

func dialStatusNode(t *testing.T, h *harness, device, token, bootID string, adapters map[string]string) *fakeNodeConn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	header := http.Header{"Authorization": []string{"Bearer " + token}}
	conn, _, err := websocket.Dial(ctx, "ws://"+h.url[len("http://"):]+"/v1/node/ws", &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "") })
	hello := encodeTestHello(t, h.g, proto.WSMessage{
		Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: device, InflightDispatchIDs: []string{},
		BootID: bootID, ResourceAdapters: adapters,
	})
	if err := conn.Write(ctx, websocket.MessageText, hello); err != nil {
		t.Fatal(err)
	}
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var reply proto.WSMessage
	if err := json.Unmarshal(data, &reply); err != nil || reply.Type != "hello_ok" {
		t.Fatalf("hello reply=%s decode=%v, want hello_ok", data, err)
	}
	return &fakeNodeConn{conn: conn}
}

func TestStatusQuarantineReasonOnBootChange(t *testing.T) {
	t.Parallel()
	clock := newStepClock()
	h := startGatewayClock(t, clock)
	nodeTok := h.addDevice(t, "mac1")
	n1 := dialStatusNode(t, h, "mac1", nodeTok, "boot_a", map[string]string{"desktop:agent-desktop": "desktop"})
	agent := h.createAgent(t, "mac1:desktop:agent-desktop")
	leaseID := leaseIDFrom(t, acquireBody(t, h, agent, map[string]any{
		"device": "mac1", "holder": "aru-test", "resources": []string{"desktop:agent-desktop"},
	}, http.StatusOK))
	if grant := n1.readFrame(t, "grant"); grant.Type != proto.WSLeaseUpdate {
		t.Fatalf("frame=%+v want lease_update", grant)
	}
	_ = n1.conn.Close(websocket.StatusGoingAway, "reboot")
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOffline)

	n2 := dialStatusNode(t, h, "mac1", nodeTok, "boot_b", map[string]string{"desktop:agent-desktop": "desktop"})
	var reclaim proto.WSMessage
	for i := 0; i < 5; i++ {
		frame := n2.readFrame(t, "after reboot")
		if frame.Type == proto.WSReclaim {
			reclaim = frame
			break
		}
	}
	if reclaim.Type != proto.WSReclaim || reclaim.LeaseID != leaseRawID(leaseID) || reclaim.Reason != proto.ReclaimRestart {
		t.Fatalf("reclaim=%+v want restart %s", reclaim, leaseID)
	}
	n2.send(t, proto.WSMessage{
		Type: proto.WSReclaimResult, Op: proto.ReclaimRestart, LeaseID: leaseRawID(leaseID),
		Device: "mac1", Status: proto.ReclaimOK, ReclaimID: reclaim.ReclaimID,
	})
	waitFor(t, "desktop quarantined after restart", func() bool {
		var state string
		err := h.g.db.QueryRow(`SELECT state FROM resource_states WHERE device=? AND resource=?`, "mac1", "desktop:agent-desktop").Scan(&state)
		return err == nil && state == lease.StateQuarantined
	})
	raw := h.do(t, h.admin, "GET", "/v1/status", nil, http.StatusOK)
	row := statusResourceJSON(t, raw, "mac1", "desktop:agent-desktop")
	if row["state"] != lease.StateQuarantined || row["reason"] != proto.ReclaimRestart {
		t.Fatalf("status row=%v body=%s", row, raw)
	}
	since, ok := row["since"].(float64)
	if !ok || since == 0 {
		t.Fatalf("since=%v", row["since"])
	}
	if row["caused_by_lease"] != leaseRawID(leaseID) {
		t.Fatalf("caused_by_lease=%v want %s", row["caused_by_lease"], leaseID)
	}
	if row["caused_by_holder"] != "aru-test" {
		t.Fatalf("caused_by_holder=%v want aru-test", row["caused_by_holder"])
	}
	if _, ok := row["lease_id"]; ok {
		t.Fatalf("quarantined row must not carry bare lease_id: %v", row)
	}
	clock.Add(100 * time.Second)
	if err := h.g.writeQuarantined("mac1", "desktop:agent-desktop", proto.ReclaimRestart, leaseRawID(leaseID), "", false); err != nil {
		t.Fatal(err)
	}
	raw = h.do(t, h.admin, "GET", "/v1/status", nil, http.StatusOK)
	row = statusResourceJSON(t, raw, "mac1", "desktop:agent-desktop")
	if row["since"].(float64) != since {
		t.Fatalf("since refreshed %v -> %v", since, row["since"])
	}
}

func TestStatusReclaimFailedDetail(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	h.addDevice(t, "mac1")
	seedReclaimID(t, h, "mac1", "rcl_fail", "echo")
	long := strings.Repeat("e", 250)
	h.g.applyReclaimResult(proto.WSMessage{
		Type: proto.WSReclaimResult, Op: "clear", Device: "mac1",
		Resources: []string{"echo"}, Status: proto.ReclaimQuarantine,
		ReclaimID: "rcl_fail", Error: long, ResourceVerdicts: []proto.ResourceVerdict{failedVerdict(1, "echo", long)},
	})
	raw := h.do(t, h.admin, "GET", "/v1/status", nil, http.StatusOK)
	row := statusResourceJSON(t, raw, "mac1", "echo")
	if row["reason"] != quarantineReclaimFailed {
		t.Fatalf("reason=%v body=%s", row["reason"], raw)
	}
	detail, _ := row["detail"].(string)
	if detail == "" || len(detail) > 200 {
		t.Fatalf("detail len=%d %q", len(detail), detail)
	}
	if detail != long[:200] {
		t.Fatalf("detail=%q want truncated", detail)
	}
}

func TestResourceStateReasonMigrationKeepsExistingRows(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	db, err := sql.Open("sqlite", sqliteDSN(filepath.Join(dir, "t.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (id TEXT PRIMARY KEY, applied_at INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	files, err := fs.Glob(sqlFS, "sql/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(files)
	var neu string
	for _, name := range files {
		if strings.Contains(name, "0302_") {
			neu = name
			break
		}
		applyMigrationFile(t, db, name)
	}
	if neu == "" {
		t.Fatal("missing 0302 migration")
	}
	if _, err := db.Exec(`INSERT INTO resource_states(device, resource, state, updated_at) VALUES ('mac1', 'echo', 'quarantined', 1)`); err != nil {
		t.Fatal(err)
	}
	applyMigrationFile(t, db, neu)
	var device, resource, state, reason, leaseID, detail string
	var since, updated int64
	if err := db.QueryRow(`SELECT device, resource, state, reason, since, lease_id, detail, updated_at FROM resource_states`).
		Scan(&device, &resource, &state, &reason, &since, &leaseID, &detail, &updated); err != nil {
		t.Fatal(err)
	}
	if device != "mac1" || resource != "echo" || state != "quarantined" || updated != 1 {
		t.Fatalf("old row lost: device=%s resource=%s state=%s updated=%d", device, resource, state, updated)
	}
	if reason != "" || since != 0 || leaseID != "" || detail != "" {
		t.Fatalf("defaults reason=%q since=%d lease_id=%q detail=%q", reason, since, leaseID, detail)
	}
}

func applyMigrationFile(t *testing.T, db *sql.DB, name string) {
	t.Helper()
	body, err := sqlFS.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := execScript(tx, string(body)); err != nil {
		_ = tx.Rollback()
		t.Fatal(name, err)
	}
	id := strings.TrimSuffix(baseName(name), ".sql")
	if _, err := tx.Exec(`INSERT INTO schema_migrations(id, applied_at) VALUES (?, ?)`, id, time.Now().Unix()); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}
