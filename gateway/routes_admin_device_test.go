package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/node"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestDeviceDisableBlocksNewUseAndPreservesLease(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	stopNode, invoker := startBlockingNode(t, h, "mac1")
	defer stopNode()
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOnline)
	agent := h.createAgent(t, "mac1:echo")
	leaseRaw := acquireBody(t, h, agent, map[string]any{"holder": "t", "device": "mac1", "resource": "echo"}, http.StatusOK)
	var acquired struct {
		ID string `json:"lease"`
	}
	if err := json.Unmarshal(leaseRaw, &acquired); err != nil {
		t.Fatal(err)
	}

	callDone := make(chan []byte, 1)
	go func() {
		callDone <- h.do(t, agent, "POST", "/v1/calls", map[string]any{
			"call_id": "inflight-before-disable", "lease_id": acquired.ID, "resource": "echo", "tool": "echo", "params": map[string]any{},
		}, http.StatusOK)
	}()
	select {
	case <-invoker.started:
	case <-time.After(10 * time.Second):
		t.Fatal("in-flight call never reached its adapter")
	}
	h.do(t, h.admin, "POST", "/v1/admin/devices/disable", map[string]any{"name": "mac1"}, http.StatusOK)
	assertDeviceStatus(t, h.g, "mac1", proto.DeviceDisabled)
	select {
	case raw := <-callDone:
		t.Fatalf("disable interrupted the in-flight call: %s", raw)
	default:
	}
	invoker.unblock()
	var completed struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(<-callDone, &completed); err != nil {
		t.Fatal(err)
	}
	if completed.Status != proto.CallSucceeded {
		t.Fatalf("in-flight call status=%q want %q", completed.Status, proto.CallSucceeded)
	}
	if got := errCode(t, acquireBody(t, h, agent, map[string]any{"holder": "t", "device": "mac1", "resource": "echo"}, http.StatusServiceUnavailable)); got != proto.DEVICE_UNAVAILABLE {
		t.Fatalf("new lease error=%s want %s", got, proto.DEVICE_UNAVAILABLE)
	}
	if got := errCode(t, h.do(t, agent, "POST", "/v1/calls", map[string]any{
		"call_id": "disabled-call", "lease_id": acquired.ID, "resource": "echo", "tool": "echo", "params": map[string]any{},
	}, http.StatusServiceUnavailable)); got != proto.DEVICE_UNAVAILABLE {
		t.Fatalf("new call error=%s want %s", got, proto.DEVICE_UNAVAILABLE)
	}
	l, err := h.g.getLease(leaseRawID(acquired.ID))
	if err != nil {
		t.Fatal(err)
	}
	if l.ReleasedAt != nil || l.ReclaimPendingAt != nil {
		t.Fatalf("disable altered existing lease: released=%v reclaim=%v", l.ReleasedAt, l.ReclaimPendingAt)
	}
	h.g.mu.Lock()
	connected := h.g.conns["mac1"] != nil
	h.g.mu.Unlock()
	if !connected {
		t.Fatal("disable disconnected the node and could interrupt in-flight calls")
	}

	if err := reportDeviceStatus(h.g, "mac1", proto.DeviceLocked, "screen locked", false); err != nil {
		t.Fatal(err)
	}
	assertDeviceStatus(t, h.g, "mac1", proto.DeviceDisabled)
	if err := h.g.setDeviceStatus("mac1", proto.DeviceOnline, proto.ProtocolVersion, "reconnected"); err != nil {
		t.Fatal(err)
	}
	assertDeviceStatus(t, h.g, "mac1", proto.DeviceDisabled)
	if err := h.g.markOffline("mac1"); err != nil {
		t.Fatal(err)
	}
	assertDeviceStatus(t, h.g, "mac1", proto.DeviceDisabled)

	h.do(t, h.admin, "POST", "/v1/admin/devices/enable", map[string]any{"name": "mac1"}, http.StatusOK)
	assertDeviceStatus(t, h.g, "mac1", proto.DeviceOffline)
	l, err = h.g.getLease(leaseRawID(acquired.ID))
	if err != nil {
		t.Fatal(err)
	}
	if l.ReleasedAt != nil || l.ReclaimPendingAt != nil {
		t.Fatalf("enable altered existing lease: released=%v reclaim=%v", l.ReleasedAt, l.ReclaimPendingAt)
	}
}

func TestDeviceDisabledSurvivesGatewayRestart(t *testing.T) {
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
	if err := g.insertDevice("mac1", "node-token"); err != nil {
		t.Fatal(err)
	}
	if err := g.setDeviceStatus("mac1", proto.DeviceLocked, proto.ProtocolVersion, "boot"); err != nil {
		t.Fatal(err)
	}
	callDeviceAdminHandler(t, g, admin, "/v1/admin/devices/disable", `{"name":"mac1"}`, http.StatusOK)
	if err := g.Close(); err != nil {
		t.Fatal(err)
	}

	restarted, err := Open(dir, lease.SystemClock{})
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	assertDeviceStatus(t, restarted, "mac1", proto.DeviceDisabled)
	callDeviceAdminHandler(t, restarted, admin, "/v1/admin/devices/enable", `{"name":"mac1"}`, http.StatusOK)
	assertDeviceStatus(t, restarted, "mac1", proto.DeviceOffline)
}

func TestDeviceAddDuplicateLeavesNoOrphanToken(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	h.addDevice(t, "mac1")
	raw := h.do(t, h.admin, "POST", "/v1/admin/devices", map[string]string{"name": "mac1"}, http.StatusBadRequest)
	if got := errCode(t, raw); got != proto.BAD_REQUEST {
		t.Fatalf("duplicate device add error=%s want %s body=%s", got, proto.BAD_REQUEST, raw)
	}
	var n int
	if err := h.g.db.QueryRow(`SELECT COUNT(1) FROM tokens WHERE kind = ? AND device = ?`, proto.KindNode, "mac1").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("duplicate device add left %d node tokens for mac1, want 1", n)
	}
}

func TestDeviceAdminRequiresExactlyOneTarget(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	h.addDevice(t, "mac1")
	agent := h.createAgent(t, "mac1:echo")
	if got := errCode(t, h.do(t, agent, "POST", "/v1/admin/devices/disable", map[string]any{"name": "mac1"}, http.StatusUnauthorized)); got != proto.UNAUTHORIZED {
		t.Fatalf("device disable with agent token error=%s want %s", got, proto.UNAUTHORIZED)
	}
	for _, path := range []string{
		"/v1/admin/devices/disable",
		"/v1/admin/devices/enable",
		"/v1/admin/devices/clear",
	} {
		for _, body := range []map[string]any{
			{},
			{"name": "mac1", "all": true},
		} {
			raw := h.do(t, h.admin, "POST", path, body, http.StatusBadRequest)
			if got := errCode(t, raw); got != proto.BAD_REQUEST {
				t.Fatalf("%s target=%v error=%s want %s", path, body, got, proto.BAD_REQUEST)
			}
		}
	}
	for _, path := range []string{
		"/v1/admin/devices/disable",
		"/v1/admin/devices/enable",
		"/v1/admin/devices/clear",
	} {
		raw := h.do(t, h.admin, "POST", path, map[string]any{"name": "missing"}, http.StatusNotFound)
		if got := errCode(t, raw); got != proto.NO_MATCH || !strings.Contains(string(raw), "device not found") {
			t.Fatalf("%s missing device should be explicit NO_MATCH, got %s", path, raw)
		}
	}
}

type blockingEcho struct {
	started     chan struct{}
	release     chan struct{}
	startedOnce sync.Once
	releaseOnce sync.Once
}

func (a *blockingEcho) unblock() { a.releaseOnce.Do(func() { close(a.release) }) }

func (a *blockingEcho) Invoke(string, []byte) ([]byte, error) {
	a.startedOnce.Do(func() { close(a.started) })
	<-a.release
	return []byte(`{"ok":true}`), nil
}

func startBlockingNode(t *testing.T, h *harness, name string) (context.CancelFunc, *blockingEcho) {
	t.Helper()
	connected := make(chan struct{}, 1)
	adapter := &blockingEcho{started: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(adapter.unblock)
	n, err := node.New(node.Config{
		GatewayURL: h.url,
		Token:      h.addDevice(t, name),
		Device:     name,
		Adapters:   testInvokersWithDeclarations(h.g, map[string]node.Invoker{"echo": adapter}),
		Connected:  connected,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = n.Run(ctx) }()
	t.Cleanup(cancel)
	select {
	case <-connected:
	case <-time.After(10 * time.Second):
		t.Fatal("node did not connect")
	}
	return cancel, adapter
}

func assertDeviceStatus(t *testing.T, g *Gateway, name, want string) {
	t.Helper()
	dev, err := g.getDevice(name)
	if err != nil {
		t.Fatal(err)
	}
	if dev.Status != want {
		t.Fatalf("device %s status=%q want %q", name, dev.Status, want)
	}
}

func callDeviceAdminHandler(t *testing.T, g *Gateway, token, path, body string, wantStatus int) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	res := httptest.NewRecorder()
	handler := g.Handler()
	handler.ServeHTTP(res, req)
	if res.Code != wantStatus {
		t.Fatalf("%s status=%d want=%d body=%s", path, res.Code, wantStatus, res.Body.String())
	}
}
