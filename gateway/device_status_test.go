package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestDeviceAllowsResourceMatrix(t *testing.T) {
	h := startGateway(t)
	cases := []struct {
		name        string
		status      string
		desktopOnly bool
		resource    string
		want        bool
	}{
		{name: "online browser", status: proto.DeviceOnline, resource: "browser:webbridge:work", want: true},
		{name: "online desktop", status: proto.DeviceOnline, resource: "desktop:agent-desktop", want: true},
		{name: "online exec", status: proto.DeviceOnline, resource: "exec", want: true},
		{name: "tool unavailable browser", status: proto.DeviceToolUnavailable, desktopOnly: true, resource: "browser:webbridge:work", want: true},
		{name: "tool unavailable desktop", status: proto.DeviceToolUnavailable, desktopOnly: true, resource: "desktop:agent-desktop"},
		{name: "tool unavailable desktop:cua", status: proto.DeviceToolUnavailable, desktopOnly: true, resource: "desktop:cua", want: true},
		{name: "tool unavailable exec is headless-allowed", status: proto.DeviceToolUnavailable, desktopOnly: true, resource: "exec", want: true},
		{name: "tool unavailable fs is headless-allowed", status: proto.DeviceToolUnavailable, desktopOnly: true, resource: "fs", want: true},
		{name: "tool unavailable other", status: proto.DeviceToolUnavailable, desktopOnly: true, resource: "echo"},
		{name: "tool unavailable ios simulator", status: proto.DeviceToolUnavailable, desktopOnly: true, resource: "ios-sim", want: true},
		{name: "tool unavailable android emulator", status: proto.DeviceToolUnavailable, desktopOnly: true, resource: "android-emu", want: true},
		{name: "tool unavailable android phone", status: proto.DeviceToolUnavailable, desktopOnly: true, resource: "android-phone", want: true},
		{name: "tool unavailable targeted phone resource", status: proto.DeviceToolUnavailable, desktopOnly: true, resource: "android-phone:usb-1", want: true},
		{name: "permission missing browser", status: proto.DevicePermissionMissing, desktopOnly: true, resource: "browser:webbridge:work", want: true},
		{name: "permission missing desktop", status: proto.DevicePermissionMissing, desktopOnly: true, resource: "desktop:agent-desktop"},
		{name: "permission missing exec is headless-allowed", status: proto.DevicePermissionMissing, resource: "exec", want: true},
		{name: "permission missing fs is headless-allowed", status: proto.DevicePermissionMissing, resource: "fs", want: true},
		{name: "permission missing ios simulator", status: proto.DevicePermissionMissing, desktopOnly: true, resource: "ios-sim", want: true},
		{name: "permission missing android emulator", status: proto.DevicePermissionMissing, desktopOnly: true, resource: "android-emu", want: true},
		{name: "permission missing android phone", status: proto.DevicePermissionMissing, desktopOnly: true, resource: "android-phone", want: true},
		{name: "offline stale desktop-only ios simulator", status: proto.DeviceOffline, desktopOnly: true, resource: "ios-sim"},
		{name: "offline exec stays denied", status: proto.DeviceOffline, resource: "exec"},
		{name: "offline fs stays denied", status: proto.DeviceOffline, resource: "fs"},
		{name: "disabled exec stays denied", status: proto.DeviceDisabled, resource: "exec"},
		{name: "disabled fs stays denied", status: proto.DeviceDisabled, resource: "fs"},
		{name: "version mismatch exec stays denied", status: proto.DeviceVersionMismatch, resource: "exec"},
		{name: "offline stale desktop-only android emulator", status: proto.DeviceOffline, desktopOnly: true, resource: "android-emu"},
		{name: "offline stale desktop-only android phone", status: proto.DeviceOffline, desktopOnly: true, resource: "android-phone"},
		{name: "disabled stale desktop-only ios simulator", status: proto.DeviceDisabled, desktopOnly: true, resource: "ios-sim"},
		{name: "disabled stale desktop-only android emulator", status: proto.DeviceDisabled, desktopOnly: true, resource: "android-emu"},
		{name: "disabled stale desktop-only android phone", status: proto.DeviceDisabled, desktopOnly: true, resource: "android-phone"},
		{name: "locked exec is headless-allowed", status: proto.DeviceLocked, resource: "exec", want: true},
		{name: "locked fs is headless-allowed", status: proto.DeviceLocked, resource: "fs", want: true},
		{name: "locked desktop stays denied", status: proto.DeviceLocked, resource: "desktop:agent-desktop"},
		{name: "locked browser stays denied", status: proto.DeviceLocked, resource: "browser:webbridge:work"},
		{name: "locked stale desktop-only ios simulator", status: proto.DeviceLocked, desktopOnly: true, resource: "ios-sim"},
		{name: "locked stale desktop-only android emulator", status: proto.DeviceLocked, desktopOnly: true, resource: "android-emu"},
		{name: "locked stale desktop-only android phone", status: proto.DeviceLocked, desktopOnly: true, resource: "android-phone"},
		{name: "tool unavailable flag false", status: proto.DeviceToolUnavailable, resource: "browser:webbridge:work"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h.g.mu.Lock()
			h.g.desktopOnly["mac1"] = tc.desktopOnly
			got := h.g.deviceAllowsResource(&deviceRow{Name: "mac1", Status: tc.status}, tc.resource)
			h.g.mu.Unlock()
			if got != tc.want {
				t.Fatalf("deviceAllowsResource(status=%q, desktop_only=%t, resource=%q)=%t want %t", tc.status, tc.desktopOnly, tc.resource, got, tc.want)
			}
		})
	}
}

func TestQueueRechecksDesktopOnlyResources(t *testing.T) {
	h := startGateway(t)
	h.addDevice(t, "mac1")
	agent := h.createAgent(t, "mac1:desktop:agent-desktop", "mac1:browser:webbridge:work", "mac1:ios-sim", "mac1:android-emu", "mac1:android-phone")
	var tokenID string
	if err := h.g.db.QueryRow(`SELECT id FROM tokens WHERE hash = ?`, hashToken(agent)).Scan(&tokenID); err != nil {
		t.Fatal(err)
	}
	if err := reportDeviceStatus(h.g, "mac1", proto.DeviceToolUnavailable, "surface_read", true); err != nil {
		t.Fatal(err)
	}
	h.declareResources(t, "mac1", "desktop:agent-desktop", "browser:webbridge:work")
	for _, resource := range []string{"ios-sim", "android-emu", "android-phone"} {
		h.bindResourceAdapter(t, "mac1", resource, "agentdevice")
	}

	desktop := &queueEntry{leaseID: mustLeaseID(t), device: "mac1", tokenID: tokenID, wants: []string{"desktop:agent-desktop"}, ttl: time.Minute, ch: make(chan queueResult, 1)}
	h.g.mu.Lock()
	h.g.enqueueLocked(desktop)
	_, err := h.g.pumpLocked(h.g.clock.Now(), "mac1")
	h.g.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if result := <-desktop.ch; !proto.Is(result.err, proto.DEVICE_UNAVAILABLE) {
		t.Fatalf("queued desktop result=%+v, want DEVICE_UNAVAILABLE", result)
	}

	browser := &queueEntry{leaseID: mustLeaseID(t), device: "mac1", tokenID: tokenID, wants: []string{"browser:webbridge:work"}, ttl: time.Minute, ch: make(chan queueResult, 1)}
	h.g.mu.Lock()
	h.g.enqueueLocked(browser)
	granted, err := h.g.pumpLocked(h.g.clock.Now(), "mac1")
	h.g.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if len(granted) != 1 || granted[0] == nil {
		t.Fatalf("queued browser grant=%v, want one lease", granted)
	}
	if result := <-browser.ch; result.err != nil || result.l == nil {
		t.Fatalf("queued browser result=%+v, want granted lease", result)
	}
	for _, resource := range []string{"ios-sim", "android-emu", "android-phone"} {
		entry := &queueEntry{leaseID: mustLeaseID(t), device: "mac1", tokenID: tokenID, wants: []string{resource}, ttl: time.Minute, ch: make(chan queueResult, 1)}
		h.g.mu.Lock()
		h.g.enqueueLocked(entry)
		granted, err := h.g.pumpLocked(h.g.clock.Now(), "mac1")
		h.g.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		if len(granted) != 1 || granted[0] == nil {
			t.Fatalf("queued %s grant=%v, want one lease", resource, granted)
		}
		if result := <-entry.ch; result.err != nil || result.l == nil {
			t.Fatalf("queued %s result=%+v, want granted lease", resource, result)
		}
	}
}

func TestDesktopOnlyStatusRevalidatesBrowserAndMobileDraining(t *testing.T) {
	old := heartbeatInterval
	heartbeatInterval = time.Hour
	t.Cleanup(func() { heartbeatInterval = old })

	h := startGateway(t)
	nodeToken := h.addDevice(t, "mac1")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	header := http.Header{"Authorization": []string{"Bearer " + nodeToken}}
	conn, _, err := websocket.Dial(ctx, "ws://"+h.url[len("http://"):]+"/v1/node/ws", &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	helloRequest, err := json.Marshal(proto.WSMessage{
		Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: "mac1", BootID: "boot_desktop_only_revalidate", InflightDispatchIDs: []string{},
		ResourceAdapters: map[string]string{
			"desktop:agent-desktop": "desktop", "browser:webbridge:work": "webbridge",
			"ios-sim": "agentdevice", "android-phone": "agentdevice",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageText, helloRequest); err != nil {
		t.Fatal(err)
	}
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var hello proto.WSMessage
	if err := json.Unmarshal(data, &hello); err != nil || hello.Type != "hello_ok" {
		t.Fatalf("hello response=%s decode=%v, want hello_ok", data, err)
	}

	agent := h.createAgent(t, "mac1:desktop:agent-desktop", "mac1:browser:webbridge:work", "mac1:ios-sim", "mac1:android-phone")
	resources := []string{"desktop:agent-desktop", "browser:webbridge:work", "ios-sim", "android-phone"}
	leaseID := leaseIDFrom(t, acquireBody(t, h, agent, map[string]any{
		"device": "mac1", "resources": resources,
	}, http.StatusOK))
	if _, _, err := conn.Read(ctx); err != nil {
		t.Fatal(err)
	}
	rawID := leaseRawID(leaseID)
	markLeasePending(t, h, rawID, proto.ReclaimRelease)
	tx, err := h.g.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, resource := range resources {
		if _, err := tx.Exec(`INSERT INTO resource_states(device, resource, state, updated_at, lease_id, reason)
			VALUES ('mac1', ?, ?, ?, ?, ?)`, resource, lease.StateDraining, h.g.clock.Now().Unix(), rawID, drainWaitingHealth); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	h.g.mu.Lock()
	sess := h.g.conns["mac1"]
	h.g.mu.Unlock()
	if sess == nil {
		t.Fatal("hello did not establish the current session")
	}
	if err := h.g.applyWSDeviceStatus(sess, proto.WSMessage{Status: proto.DeviceToolUnavailable, Reason: "surface_read", DesktopOnly: true}); err != nil {
		t.Fatal(err)
	}
	readCtx, stopRead := context.WithTimeout(context.Background(), 2*time.Second)
	defer stopRead()
	_, payload, err := conn.Read(readCtx)
	if err != nil {
		t.Fatalf("DesktopOnly status revalidate dispatched=false, want true: %v", err)
	}
	var request proto.WSMessage
	if err := json.Unmarshal(payload, &request); err != nil {
		t.Fatal(err)
	}
	wantResources := map[string]bool{"browser:webbridge:work": true, "ios-sim": true, "android-phone": true}
	if request.Type != proto.WSReclaimClear || request.Op != proto.ReclaimRevalidate || len(request.Resources) != len(wantResources) {
		t.Fatalf("DesktopOnly revalidate payload=%s, want browser and mobile resources", payload)
	}
	for _, resource := range request.Resources {
		if !wantResources[resource] {
			t.Fatalf("DesktopOnly revalidate included %q: payload=%s", resource, payload)
		}
	}

	h.g.applyReclaimResult(proto.WSMessage{
		Type: proto.WSReclaimResult, Op: proto.ReclaimRevalidate, Device: "mac1", LeaseID: request.LeaseID,
		Resources: request.Resources, Status: proto.ReclaimOK,
		ReclaimID: request.ReclaimID,
	})
	for resource, want := range map[string]string{
		"desktop:agent-desktop": lease.StateDraining, "browser:webbridge:work": lease.StateAvailable,
		"ios-sim": lease.StateAvailable, "android-phone": lease.StateAvailable,
	} {
		var got string
		err := h.g.db.QueryRow(`SELECT state FROM resource_states WHERE device = ? AND resource = ?`, "mac1", resource).Scan(&got)
		if err == sql.ErrNoRows {
			got = lease.StateAvailable
		} else if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("after browser revalidate %s state=%q want %q", resource, got, want)
		}
	}
}

func TestDeviceStatusReadyFramePumpsWaitingLeaseAndPushesGrant(t *testing.T) {
	h := startGateway(t)
	nodeToken := h.addDevice(t, "mac1")
	node := dialFakeNode(t, h, "mac1", nodeToken, map[string]string{"echo": "echo"})
	pump := startFramePump(t, node)
	pingCtx, cancelPing := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelPing()
	if err := node.conn.Ping(pingCtx); err != nil {
		t.Fatalf("post-hello readLoop ping barrier: %v", err)
	}
	if err := h.g.writeToolUnavailable("mac1", "echo", "daemon down"); err != nil {
		t.Fatal(err)
	}
	agent := h.createAgent(t, "mac1:echo")
	id, err := h.g.lookupToken(agent)
	if err != nil {
		t.Fatal(err)
	}
	entry := &queueEntry{
		leaseID: mustLeaseID(t), device: "mac1", tokenID: id.tokenID,
		wants: []string{"echo"}, ttl: time.Minute, ch: make(chan queueResult, 1),
	}
	h.g.mu.Lock()
	h.g.enqueueLocked(entry)
	h.g.mu.Unlock()

	node.send(t, proto.WSMessage{
		Type: proto.WSDeviceStatus, Status: proto.DeviceOnline,
		ResourceReadiness: []proto.ResourceReadiness{{Resource: "echo", Ready: true, Seq: 1}},
	})
	select {
	case result := <-entry.ch:
		if result.err != nil {
			t.Fatalf("ready status queue error: %v", result.err)
		}
		if result.l == nil {
			t.Fatal("ready status queue returned nil lease; want lease grant")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ready status did not grant queued lease")
	}
	grant := pump.readFrame(t, "ready status lease grant")
	if grant.Type != proto.WSLeaseUpdate || grant.Op != "grant" || grant.Lease == nil || grant.Lease.ID != entry.leaseID {
		t.Fatalf("ready status grant=%+v; want lease_update grant for %s", grant, entry.leaseID)
	}
}

func TestDeviceStatusFromNode(t *testing.T) {
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	header := http.Header{}
	header.Set("Authorization", "Bearer "+nodeTok)
	conn, _, err := websocket.Dial(ctx, "ws://"+h.url[len("http://"):]+"/v1/node/ws", &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	hello, err := json.Marshal(proto.WSMessage{
		Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: "mac1", BootID: "boot_status", InflightDispatchIDs: []string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageText, hello); err != nil {
		t.Fatal(err)
	}
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var reply proto.WSMessage
	if err := json.Unmarshal(data, &reply); err != nil {
		t.Fatal(err)
	}
	if reply.Type != "hello_ok" {
		t.Fatalf("reply=%+v", reply)
	}
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOnline)
	st, err := json.Marshal(proto.WSMessage{Type: proto.WSDeviceStatus, Status: proto.DeviceToolUnavailable, Reason: "surface_read", DesktopOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageText, st); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, h, h.admin, "mac1", proto.DeviceToolUnavailable)
	statusRaw := h.do(t, h.admin, http.MethodGet, "/v1/status", nil, http.StatusOK)
	var status struct {
		Devices []struct {
			DesktopOnly json.RawMessage `json:"desktop_only"`
		} `json:"devices"`
	}
	if err := json.Unmarshal(statusRaw, &status); err != nil || len(status.Devices) != 1 || string(status.Devices[0].DesktopOnly) != "true" {
		t.Fatalf("status desktop_only payload=%s decode=%v", statusRaw, err)
	}
	st, err = json.Marshal(proto.WSMessage{Type: proto.WSDeviceStatus, Status: proto.DeviceLocked, Reason: "screen locked"})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageText, st); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, h, h.admin, "mac1", proto.DeviceLocked)
	statusRaw = h.do(t, h.admin, http.MethodGet, "/v1/status", nil, http.StatusOK)
	if err := json.Unmarshal(statusRaw, &status); err != nil || len(status.Devices) != 1 || string(status.Devices[0].DesktopOnly) != "false" {
		t.Fatalf("locked status desktop_only payload=%s decode=%v", statusRaw, err)
	}
}
