package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestRecoverDeviceStatuses(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	admin, err := Init(dir)
	if err != nil {
		t.Fatal(err)
	}
	g, err := Open(dir, lease.SystemClock{})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, status string
		disabled     bool
		reported     any
		wantStatus   string
		wantReported sql.NullString
	}{
		{"online", proto.DeviceOnline, false, proto.DeviceOnline, proto.DeviceOffline, sql.NullString{String: proto.DeviceOffline, Valid: true}},
		{"locked", proto.DeviceLocked, false, proto.DeviceLocked, proto.DeviceOffline, sql.NullString{String: proto.DeviceOffline, Valid: true}},
		{"permission", proto.DevicePermissionMissing, false, proto.DevicePermissionMissing, proto.DeviceOffline, sql.NullString{String: proto.DeviceOffline, Valid: true}},
		{"tool", proto.DeviceToolUnavailable, false, proto.DeviceToolUnavailable, proto.DeviceOffline, sql.NullString{String: proto.DeviceOffline, Valid: true}},
		{"disabled", proto.DeviceDisabled, true, proto.DeviceLocked, proto.DeviceDisabled, sql.NullString{String: proto.DeviceOffline, Valid: true}},
		{"disabled-empty", proto.DeviceDisabled, true, nil, proto.DeviceDisabled, sql.NullString{}},
		{"disabled-blank", proto.DeviceDisabled, true, "", proto.DeviceDisabled, sql.NullString{Valid: true}},
		{"version", proto.DeviceVersionMismatch, false, proto.DeviceVersionMismatch, proto.DeviceVersionMismatch, sql.NullString{String: proto.DeviceVersionMismatch, Valid: true}},
		{"offline", proto.DeviceOffline, false, proto.DeviceOffline, proto.DeviceOffline, sql.NullString{String: proto.DeviceOffline, Valid: true}},
	}
	for _, tc := range cases {
		if err := g.insertDevice(tc.name, "node-token"); err != nil {
			t.Fatal(err)
		}
		if _, err := g.db.Exec(`UPDATE devices SET status = ?, reported_status = ?, disabled = ? WHERE name = ?`, tc.status, tc.reported, tc.disabled, tc.name); err != nil {
			t.Fatal(err)
		}
	}
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}
	g, err = Open(dir, lease.SystemClock{})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()

	req := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
	req.Header.Set("Authorization", "Bearer "+admin)
	resp := httptest.NewRecorder()
	g.Handler().ServeHTTP(resp, req)
	if resp.Code != http.StatusOK {
		t.Fatalf("status HTTP %d: %s", resp.Code, resp.Body)
	}
	var body struct {
		Devices []struct{ Name, Status string } `json:"devices"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	statuses := make(map[string]string)
	for _, d := range body.Devices {
		statuses[d.Name] = d.Status
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var status string
			var reported sql.NullString
			if err := g.db.QueryRow(`SELECT status, reported_status FROM devices WHERE name = ?`, tc.name).Scan(&status, &reported); err != nil {
				t.Fatal(err)
			}
			if status != tc.wantStatus || reported != tc.wantReported || statuses[tc.name] != tc.wantStatus {
				t.Errorf("database status=%q reported=%+v, HTTP status=%q; want status=%q reported=%+v", status, reported, statuses[tc.name], tc.wantStatus, tc.wantReported)
			}
		})
	}
	callDeviceAdminHandler(t, g, admin, "/v1/admin/devices/enable", `{"name":"disabled"}`, http.StatusOK)
	assertDeviceStatus(t, g, "disabled", proto.DeviceOffline)

	// A real hello followed by a status frame restores the connected node's report.
	nodeToken, rec, err := newToken(proto.KindNode, "", "locked")
	if err != nil {
		t.Fatal(err)
	}
	if err := g.insertToken(rec); err != nil {
		t.Fatal(err)
	}
	if _, err := g.db.Exec(`UPDATE devices SET node_token_id = ? WHERE name = ?`, rec.id, "locked"); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(g.Handler())
	defer srv.Close()
	h := &harness{g: g, url: srv.URL, admin: admin, client: srv.Client()}
	n := dialStatusNode(t, h, "locked", nodeToken, "boot", map[string]string{"echo": "echo"})
	assertDeviceStatus(t, g, "locked", proto.DeviceOnline)
	n.send(t, proto.WSMessage{Type: proto.WSDeviceStatus, Status: proto.DevicePermissionMissing})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	readDone := make(chan struct{})
	go func() { defer close(readDone); _, _, _ = n.conn.Read(ctx) }()
	if err := n.conn.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	assertDeviceStatus(t, g, "locked", proto.DevicePermissionMissing)
	var after struct {
		Devices []struct{ Name, Status string } `json:"devices"`
	}
	if err := json.Unmarshal(h.do(t, admin, http.MethodGet, "/v1/status", nil, http.StatusOK), &after); err != nil {
		t.Fatal(err)
	}
	for _, d := range after.Devices {
		if d.Name == "locked" {
			statuses[d.Name] = d.Status
		}
	}
	if statuses["locked"] != proto.DevicePermissionMissing {
		t.Errorf("reconnected HTTP status=%q", statuses["locked"])
	}
	_ = n.conn.Close(websocket.StatusNormalClosure, "")
	<-readDone
}
