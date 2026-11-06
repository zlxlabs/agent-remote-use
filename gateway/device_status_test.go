package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/coder/websocket"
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
		{name: "online browser", status: proto.DeviceOnline, resource: "browser:work", want: true},
		{name: "online desktop", status: proto.DeviceOnline, resource: "desktop", want: true},
		{name: "online exec", status: proto.DeviceOnline, resource: "exec", want: true},
		{name: "tool unavailable browser", status: proto.DeviceToolUnavailable, desktopOnly: true, resource: "browser:work", want: true},
		{name: "tool unavailable desktop", status: proto.DeviceToolUnavailable, desktopOnly: true, resource: "desktop"},
		{name: "tool unavailable exec", status: proto.DeviceToolUnavailable, desktopOnly: true, resource: "exec"},
		{name: "tool unavailable other", status: proto.DeviceToolUnavailable, desktopOnly: true, resource: "echo"},
		{name: "permission missing browser", status: proto.DevicePermissionMissing, desktopOnly: true, resource: "browser:work", want: true},
		{name: "permission missing desktop", status: proto.DevicePermissionMissing, desktopOnly: true, resource: "desktop"},
		{name: "offline stale desktop-only", status: proto.DeviceOffline, desktopOnly: true, resource: "browser:work"},
		{name: "disabled stale desktop-only", status: proto.DeviceDisabled, desktopOnly: true, resource: "browser:work"},
		{name: "locked stale desktop-only", status: proto.DeviceLocked, desktopOnly: true, resource: "browser:work"},
		{name: "tool unavailable flag false", status: proto.DeviceToolUnavailable, resource: "browser:work"},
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
	agent := h.createAgent(t, "mac1:desktop", "mac1:browser:work")
	var tokenID string
	if err := h.g.db.QueryRow(`SELECT id FROM tokens WHERE hash = ?`, hashToken(agent)).Scan(&tokenID); err != nil {
		t.Fatal(err)
	}
	if err := h.g.applyDeviceStatus("mac1", proto.DeviceToolUnavailable, "surface_read", true); err != nil {
		t.Fatal(err)
	}

	desktop := &queueEntry{device: "mac1", tokenID: tokenID, wants: []string{"desktop"}, ttl: time.Minute, ch: make(chan queueResult, 1)}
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

	browser := &queueEntry{device: "mac1", tokenID: tokenID, wants: []string{"browser:work"}, ttl: time.Minute, ch: make(chan queueResult, 1)}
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
		Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: "mac1", BootID: "boot_status",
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
