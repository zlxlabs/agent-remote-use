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
	g := &Gateway{}
	resources := []string{"browser:webbridge:work", lease.ResourceDesktop, "desktop:cua", "exec", "fs", "echo", "ios-sim", "android-emu", "android-phone", "android-phone:usb-1"}
	for _, tc := range []struct {
		status        string
		all, headless bool
	}{
		{status: proto.DeviceOnline, all: true},
		{status: proto.DeviceLocked, headless: true},
		{status: proto.DevicePermissionMissing, headless: true},
		{status: proto.DeviceOffline},
		{status: proto.DeviceDisabled},
		{status: proto.DeviceVersionMismatch},
	} {
		for _, resource := range resources {
			t.Run(tc.status+"/"+resource, func(t *testing.T) {
				want := tc.all || tc.headless && (resource == "exec" || resource == "fs")
				if got := g.deviceAllowsResource(&deviceRow{Status: tc.status}, resource); got != want {
					t.Fatalf("deviceAllowsResource(%s, %s) = %t, want %t", tc.status, resource, got, want)
				}
			})
		}
	}
}

func TestQueueRechecksDesktopReadiness(t *testing.T) {
	h := startGateway(t)
	h.addDevice(t, "mac1")
	agent := h.createAgent(t, "mac1:desktop:agent-desktop", "mac1:browser:webbridge:work", "mac1:ios-sim", "mac1:android-emu", "mac1:android-phone")
	var tokenID string
	if err := h.g.db.QueryRow(`SELECT id FROM tokens WHERE hash = ?`, hashToken(agent)).Scan(&tokenID); err != nil {
		t.Fatal(err)
	}
	if err := reportDeviceStatus(h.g, "mac1", proto.DeviceOnline, "", proto.ResourceReadiness{Resource: lease.ResourceDesktop, Seq: 1, Reason: "surface_read"}); err != nil {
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

func TestOnlineStatusRevalidatesBrowserAndMobileWithDesktopFailure(t *testing.T) {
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
	helloRequest := encodeTestHello(t, h.g, proto.WSMessage{
		Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: "mac1", BootID: "boot_revalidate", InflightDispatchIDs: []string{},
		ResourceAdapters: map[string]string{
			"desktop:agent-desktop": "desktop", "browser:webbridge:work": "webbridge",
			"ios-sim": "agentdevice", "android-phone": "agentdevice",
		},
	})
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
	if err := h.g.applyWSDeviceStatus(sess, proto.WSMessage{Status: proto.DeviceOnline, ResourceReadiness: []proto.ResourceReadiness{{Resource: lease.ResourceDesktop, Seq: 1, Reason: "surface_read"}}}); err != nil {
		t.Fatal(err)
	}
	readCtx, stopRead := context.WithTimeout(context.Background(), 2*time.Second)
	defer stopRead()
	_, payload, err := conn.Read(readCtx)
	if err != nil {
		t.Fatalf("online status did not dispatch revalidation: %v", err)
	}
	var request proto.WSMessage
	if err := json.Unmarshal(payload, &request); err != nil {
		t.Fatal(err)
	}
	wantResources := map[string]bool{lease.ResourceDesktop: true, "browser:webbridge:work": true, "ios-sim": true, "android-phone": true}
	if request.Type != proto.WSReclaimClear || request.Op != proto.ReclaimRevalidate || len(request.Resources) != len(wantResources) {
		t.Fatalf("revalidate payload=%s, want desktop, browser and mobile resources", payload)
	}
	for _, resource := range request.Resources {
		if !wantResources[resource] {
			t.Fatalf("revalidation unexpectedly included %q: payload=%s", resource, payload)
		}
	}

	verdicts := readyVerdicts(2, request.Resources...)
	for i := range verdicts {
		if verdicts[i].Resource == lease.ResourceDesktop {
			verdicts[i].Ready = false
			verdicts[i].FailedStep = proto.ReclaimStepHealth
			verdicts[i].Reason = "surface_read"
		}
	}
	h.g.applyReclaimResult(proto.WSMessage{
		Type: proto.WSReclaimResult, Op: proto.ReclaimRevalidate, Device: "mac1", LeaseID: request.LeaseID,
		Resources: request.Resources, Status: proto.ReclaimOK,
		ReclaimID: request.ReclaimID, ResourceVerdicts: verdicts,
	})
	for resource, want := range map[string]string{
		"desktop:agent-desktop": lease.StateToolUnavail, "browser:webbridge:work": lease.StateAvailable,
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
	hello := encodeTestHello(t, h.g, proto.WSMessage{
		Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: "mac1", BootID: "boot_status", InflightDispatchIDs: []string{},
		ResourceAdapters: map[string]string{lease.ResourceDesktop: "desktop"},
	})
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
	st, err := json.Marshal(proto.WSMessage{Type: proto.WSDeviceStatus, Status: proto.DeviceOnline, ResourceReadiness: []proto.ResourceReadiness{{Resource: lease.ResourceDesktop, Seq: 1, Reason: "surface_read"}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageText, st); err != nil {
		t.Fatal(err)
	}
	st, err = json.Marshal(proto.WSMessage{Type: proto.WSDeviceStatus, Status: proto.DeviceLocked, Reason: "screen locked"})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageText, st); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, h, h.admin, "mac1", proto.DeviceLocked)
	assertBootFault(t, h, "mac1", lease.ResourceDesktop, "boot_status", "surface_read")
	statusRaw := h.do(t, h.admin, http.MethodGet, "/v1/status", nil, http.StatusOK)
	var status struct {
		Devices []struct {
			Status    string                                     `json:"status"`
			Resources []struct{ Resource, State, Reason string } `json:"resources"`
		} `json:"devices"`
	}
	if err := json.Unmarshal(statusRaw, &status); err != nil || len(status.Devices) != 1 || status.Devices[0].Status != proto.DeviceLocked || len(status.Devices[0].Resources) != 1 || status.Devices[0].Resources[0].Reason != "surface_read" {
		t.Fatalf("locked status with desktop readiness payload=%s decode=%v", statusRaw, err)
	}
}
