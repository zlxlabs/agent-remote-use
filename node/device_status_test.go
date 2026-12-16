package node

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/adapter/webbridge"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

type countingInv struct{ n atomic.Int64 }

func TestWebBridgeExtensionDisconnectedReadinessFrames(t *testing.T) {
	var connected atomic.Bool
	var probes atomic.Int64
	var rejectClose atomic.Bool
	var closes atomic.Int64
	connected.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status":
			probes.Add(1)
			if connected.Load() {
				_, _ = w.Write([]byte(`{"running":true,"extension_connected":true,"version":"v2.0.32"}`))
			} else {
				_, _ = w.Write([]byte(`{"running":true,"extension_connected":false,"version":"v2.0.32"}`))
			}
		case "/command":
			closes.Add(1)
			if rejectClose.Load() {
				_, _ = w.Write([]byte(`{"ok":false,"error":{"code":"rejected","message":"close rejected"}}`))
				return
			}
			_, _ = w.Write([]byte(`{"ok":true,"data":{"success":true}}`))
		}
	}))
	t.Cleanup(server.Close)
	count := 2
	adapter, err := webbridge.New(webbridge.Config{DataDir: t.TempDir(), Profile: webbridge.Profile{
		Name: "work", Port: server.Listener.Addr().(*net.TCPAddr).Port, Slots: &count,
		Command: "/bin/sh", Args: []string{"-c", "exec sleep 60", "--", "--addr", "127.0.0.1:{port}"},
	}, Client: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	if err := adapter.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adapter.Close() })
	adapters := map[string]Invoker{}
	for _, slot := range webbridge.OpenSlots(adapter) {
		adapters[slot.Resource()] = slot
	}
	n, err := New(Config{GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1", Adapters: adapters})
	if err != nil {
		t.Fatal(err)
	}
	frame := func() proto.WSMessage {
		t.Helper()
		before := probes.Load()
		msg := n.statusMessage()
		if got := probes.Load() - before; got != 1 {
			t.Fatalf("status probes=%d, want one per profile", got)
		}
		payload, err := json.Marshal(msg)
		if err != nil {
			t.Fatal(err)
		}
		var decoded proto.WSMessage
		if err := json.Unmarshal(payload, &decoded); err != nil {
			t.Fatal(err)
		}
		n.recordReadinessFrame(msg.ResourceReadiness)
		return decoded
	}
	if got := frame().ResourceReadiness; len(got) != 2 || !got[0].Ready || !got[1].Ready {
		t.Fatalf("initial readiness=%+v", got)
	}
	if got := frame().ResourceReadiness; len(got) != 2 || !got[0].Ready || !got[1].Ready {
		t.Fatalf("repeated ready readiness=%+v", got)
	}
	connected.Store(false)
	got := frame().ResourceReadiness
	if len(got) != 2 {
		t.Fatalf("disconnected readiness=%+v", got)
	}
	for _, item := range got {
		if item.Ready || !strings.Contains(item.Reason, "webbridge-extension-disconnected") {
			t.Fatalf("disconnected item=%+v", item)
		}
	}
	connected.Store(true)
	got = frame().ResourceReadiness
	if len(got) != 2 || !got[0].Ready || !got[1].Ready {
		t.Fatalf("reconnected readiness=%+v", got)
	}
	// A new node receives the old lease grant before the restart reclaim.
	resource := "browser:webbridge:work#1"
	n.applyLease(proto.WSMessage{Op: "grant", Lease: &proto.LeaseWire{ID: "replayed", Device: "mac1", Resources: []string{resource}}})
	connected.Store(false)
	var reclaimed proto.WSMessage
	n.runReclaim(proto.WSMessage{LeaseID: "replayed", Reason: proto.ReclaimRestart, LeaseResources: []string{resource}}, func(msg proto.WSMessage) error { reclaimed = msg; return nil })
	if len(reclaimed.ResourceVerdicts) != 1 || reclaimed.ResourceVerdicts[0].Clean != proto.CleanUnknown {
		t.Fatalf("restart reclaim=%+v; replayed lease must remain unproven", reclaimed)
	}
	for _, op := range []string{proto.ReclaimRevalidate, proto.ReclaimSelfHeal} {
		res := n.clearResult(proto.WSMessage{Op: op, LeaseID: "replayed", Resources: []string{resource}})
		if len(res.ResourceVerdicts) != 1 || res.ResourceVerdicts[0].Clean != proto.CleanUnknown {
			t.Fatalf("%s after restart=%+v", op, res)
		}
	}
	connected.Store(true)
	rejectClose.Store(true)
	res := n.clearResult(proto.WSMessage{Op: "clear", LeaseID: "replayed", Resources: []string{resource}})
	if len(res.ResourceVerdicts) != 1 || res.ResourceVerdicts[0].Clean != proto.CleanUnknown || closes.Load() != 1 {
		t.Fatalf("online clear must require close_session: result=%+v closes=%d", res, closes.Load())
	}
	connected.Store(false)
	res = n.clearResult(proto.WSMessage{Op: "clear", LeaseID: "replayed", Resources: []string{resource}})
	if len(res.ResourceVerdicts) != 1 || res.ResourceVerdicts[0].Clean != proto.CleanProven || res.ResourceVerdicts[0].Ready {
		t.Fatalf("offline admin clear=%+v", res)
	}
}

func (c *countingInv) Invoke(string, []byte) ([]byte, error) {
	c.n.Add(1)
	return []byte(`{"ok":true}`), nil
}

func TestLockedCallFailsFast(t *testing.T) {
	inv := &countingInv{}
	n, err := New(Config{
		GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1",
		Probe:    &Probe{Locked: func() (bool, error) { return true, nil }},
		Adapters: map[string]Invoker{"echo": inv},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := n.handleCall(proto.WSMessage{
		CallID: "c1", DispatchID: "d1", LeaseID: "L1", Resource: "echo", Tool: "echo",
		Params: json.RawMessage(`{}`),
	})
	if got.Status != proto.CallFailed || !strings.HasPrefix(got.Error, proto.DEVICE_UNAVAILABLE) {
		t.Fatalf("got=%+v", got)
	}
	if inv.n.Load() != 0 {
		t.Fatal("upstream invoked while locked")
	}
}

// #313：锁屏、会话不可用与桌面探活失败都不拦 headless 资源（exec/fs）；
// desktop 在锁屏下仍被拒。改坏 checkDeviceReady 的 headless 放行会红。
func TestHeadlessAllowedWhenLockedOrSessionUnavailable(t *testing.T) {
	locked := &Probe{Locked: func() (bool, error) { return true, nil }}
	nonInteractive := &Probe{SessionState: func() (sessionState, error) { return sessionState{ID: 0}, nil }}
	desktopFail := &Probe{DesktopHealth: func() error { return proto.NewError(proto.TOOL_UNAVAILABLE, "surface_read") }}
	cases := []struct {
		name     string
		probe    *Probe
		resource string
	}{
		{name: "exec while locked", probe: locked, resource: "exec"},
		{name: "fs while locked", probe: locked, resource: "fs"},
		{name: "exec without interactive session", probe: nonInteractive, resource: "exec"},
		{name: "fs without interactive session", probe: nonInteractive, resource: "fs"},
		{name: "exec after desktop failure", probe: desktopFail, resource: "exec"},
		{name: "desktop while locked stays denied", probe: locked, resource: "desktop:agent-desktop"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			n, err := New(Config{GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1", Probe: tc.probe})
			if err != nil {
				t.Fatal(err)
			}
			err = n.checkDeviceReady(tc.resource)
			if tc.resource == "desktop:agent-desktop" {
				if err == nil || !strings.HasPrefix(err.Error(), proto.DEVICE_UNAVAILABLE) {
					t.Fatalf("checkDeviceReady(%q) while locked = %v, want %s", tc.resource, err, proto.DEVICE_UNAVAILABLE)
				}
				return
			}
			if err != nil {
				t.Fatalf("headless resource %q must be ready despite device state, got %v", tc.resource, err)
			}
		})
	}
}

func TestInteractiveWTSSession(t *testing.T) {
	cases := []struct {
		name         string
		sessionID    uint32
		connectState uint32
		want         bool
	}{
		{name: "active", sessionID: 1, connectState: 0, want: true},
		{name: "disconnected RDP", sessionID: 3, connectState: 4, want: true},
		{name: "session zero active", sessionID: 0, connectState: 0, want: false},
		{name: "session zero disconnected", sessionID: 0, connectState: 4, want: false},
		{name: "connected", sessionID: 3, connectState: 1, want: false},
		{name: "connect query", sessionID: 3, connectState: 2, want: false},
		{name: "shadow", sessionID: 3, connectState: 3, want: false},
		{name: "idle", sessionID: 3, connectState: 5, want: false},
		{name: "reset", sessionID: 3, connectState: 6, want: false},
		{name: "down", sessionID: 3, connectState: 7, want: false},
		{name: "initializing", sessionID: 3, connectState: 8, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := isInteractiveWTSSession(tc.sessionID, tc.connectState)
			if got != tc.want {
				t.Fatalf("isInteractiveWTSSession(%d, %d) = %t, want %t", tc.sessionID, tc.connectState, got, tc.want)
			}
		})
	}
}

func TestSession0UnavailableIgnoresEmptyList(t *testing.T) {
	inv := &countingInv{}
	n, err := New(Config{
		GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "win1",
		Probe: &Probe{
			SessionState:  func() (sessionState, error) { return sessionState{ID: 0, Interactive: false}, nil },
			DesktopHealth: func() error { return nil },
		},
		Adapters: map[string]Invoker{"echo": inv},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := n.handleCall(proto.WSMessage{
		CallID: "c1", DispatchID: "d1", LeaseID: "L1", Resource: "echo", Tool: "echo",
		Params: json.RawMessage(`{}`),
	})
	if !strings.HasPrefix(got.Error, proto.DEVICE_UNAVAILABLE) {
		t.Fatalf("got=%+v", got)
	}
	if inv.n.Load() != 0 {
		t.Fatal("empty window list treated as success")
	}
}

func TestNonInteractiveSessionUnavailable(t *testing.T) {
	cases := []struct {
		name string
		ss   sessionState
	}{
		{"windows session 0", sessionState{ID: 0, Interactive: false}},
		// 会话 ID 非零但平台判为非交互（例如 WTS 的其他连接状态）同样不可用
		{"windows other state", sessionState{ID: 3, Interactive: false}},
		// 非 Windows 平台的 SSH/系统域（macOS managername=System）
		{"darwin ssh", sessionState{ID: 1, Interactive: false}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			inv := &countingInv{}
			n, err := New(Config{
				GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "dev1",
				Probe: &Probe{
					SessionState:  func() (sessionState, error) { return c.ss, nil },
					DesktopHealth: func() error { return nil },
				},
				Adapters: map[string]Invoker{"echo": inv},
			})
			if err != nil {
				t.Fatal(err)
			}
			got := n.handleCall(proto.WSMessage{
				CallID: "c1", DispatchID: "d1", LeaseID: "L1", Resource: "echo", Tool: "echo",
				Params: json.RawMessage(`{}`),
			})
			if !strings.HasPrefix(got.Error, proto.DEVICE_UNAVAILABLE) {
				t.Fatalf("ss=%+v got=%+v", c.ss, got)
			}
			if inv.n.Load() != 0 {
				t.Fatal("upstream invoked while session unavailable")
			}
		})
	}

	// 确认交互会话不因会话判定失败
	n, err := New(Config{
		GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1",
		Probe: &Probe{
			SessionState:  func() (sessionState, error) { return sessionState{ID: 1, Interactive: true}, nil },
			DesktopHealth: func() error { return nil },
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := n.checkDeviceReady("echo"); err != nil {
		t.Fatalf("interactive session should pass session check: %v", err)
	}
}

func TestSessionStateErrorUnavailable(t *testing.T) {
	// 无法确认会话状态判不可用，不判可用
	inv := &countingInv{}
	n, err := New(Config{
		GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "win1",
		Probe: &Probe{
			SessionState:  func() (sessionState, error) { return sessionState{}, errors.New("wts query failed") },
			DesktopHealth: func() error { return nil },
		},
		Adapters: map[string]Invoker{"echo": inv},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := n.handleCall(proto.WSMessage{
		CallID: "c1", DispatchID: "d1", LeaseID: "L1", Resource: "echo", Tool: "echo",
		Params: json.RawMessage(`{}`),
	})
	if !strings.HasPrefix(got.Error, proto.DEVICE_UNAVAILABLE) {
		t.Fatalf("got=%+v", got)
	}
	if !strings.Contains(got.Error, "wts query failed") {
		t.Fatalf("probe error not carried: %+v", got)
	}
}

type desktopSessionInv struct{}

func (*desktopSessionInv) Invoke(string, []byte) ([]byte, error) {
	return []byte(`{"ok":true}`), nil
}

func (*desktopSessionInv) Decl() proto.AdapterDecl {
	return proto.AdapterDecl{Name: "desktop", Resource: "desktop:agent-desktop"}
}

func TestRejectAgentSession(t *testing.T) {
	n, err := New(Config{
		GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1",
		Adapters: map[string]Invoker{"desktop:agent-desktop": &desktopSessionInv{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := n.handleCall(proto.WSMessage{
		CallID: "c1", DispatchID: "d1", LeaseID: "L1", Resource: "desktop:agent-desktop", Tool: "set-value",
		Params: json.RawMessage(`{"session":"stolen","value":"x"}`),
	})
	if !strings.HasPrefix(got.Error, proto.BAD_REQUEST) {
		t.Fatalf("got=%+v", got)
	}
}

func TestSurfaceReadFailureReportedAsToolUnavailable(t *testing.T) {
	cases := []struct {
		name, output, wantStatus, wantReason string
	}{
		{"other ax_error retry safe", `{"error":{"code":"PERM_DENIED","details":{"kind":"surface_read","ax_error":-25204},"disposition":{"retry":"safe"}}}`, proto.DeviceToolUnavailable, "upstream temporary accessibility surface read failure"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertDesktopHealthStatus(t, tc.output, tc.wantStatus, tc.wantReason)
		})
	}
}

func TestAXError25211ReportedAsPermissionMissing(t *testing.T) {
	fixture, err := os.ReadFile(filepath.Join("..", "adapter", "desktop", "testdata", "surface_read_retry_safe.json"))
	if err != nil {
		t.Fatal(err)
	}
	assertDesktopHealthStatus(t, strings.TrimSpace(string(fixture)), proto.DevicePermissionMissing, "authorization does not match")
}

func assertDesktopHealthStatus(t *testing.T, output, wantStatus, wantReason string) {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "agent-desktop")
	argvLog := filepath.Join(t.TempDir(), "argv.log")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$ARU_ARGV_LOG\"\nprintf '%s\\n' '" + output + "'\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ARU_ARGV_LOG", argvLog)
	n, err := New(Config{
		GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1",
		DesktopBin: bin,
	})
	if err != nil {
		t.Fatal(err)
	}
	msg := n.statusMessage()
	if msg.Status != wantStatus || !msg.DesktopOnly || !strings.Contains(msg.Reason, wantReason) {
		t.Fatalf("node status = %+v, want %s desktop_only=true reason %q", msg, wantStatus, wantReason)
	}
	for _, item := range msg.ResourceReadiness {
		if item.Resource == "desktop:agent-desktop" && !item.Ready {
			t.Fatalf("device-level desktop status leaked into resource_readiness: %+v", item)
		}
	}
	argv, err := os.ReadFile(argvLog)
	if err != nil {
		t.Fatal(err)
	}
	if string(argv) != "list-windows\n" {
		t.Fatalf("actual probe argv = %q, want one list-windows call", argv)
	}
}

func TestDesktopOnlyReadinessIsResourceScoped(t *testing.T) {
	cases := []struct {
		name      string
		probe     *Probe
		resource  string
		wantError string
		wantOnly  bool
	}{
		{name: "browser after desktop failure", probe: &Probe{DesktopHealth: func() error { return proto.NewError(proto.TOOL_UNAVAILABLE, "surface_read") }}, resource: "browser:webbridge:work", wantOnly: true},
		{name: "desktop after desktop failure", probe: &Probe{DesktopHealth: func() error { return proto.NewError(proto.TOOL_UNAVAILABLE, "surface_read") }}, resource: "desktop:agent-desktop", wantError: proto.TOOL_UNAVAILABLE, wantOnly: true},
		{name: "exec after desktop failure is headless-allowed", probe: &Probe{DesktopHealth: func() error { return proto.NewError(proto.TOOL_UNAVAILABLE, "surface_read") }}, resource: "exec", wantOnly: true},
		{name: "other resource after desktop failure", probe: &Probe{DesktopHealth: func() error { return proto.NewError(proto.TOOL_UNAVAILABLE, "surface_read") }}, resource: "echo", wantError: proto.TOOL_UNAVAILABLE, wantOnly: true},
		{name: "desktop:cua after desktop failure", probe: &Probe{DesktopHealth: func() error { return proto.NewError(proto.TOOL_UNAVAILABLE, "surface_read") }}, resource: "desktop:cua", wantOnly: true},
		{name: "browser while locked", probe: &Probe{Locked: func() (bool, error) { return true, nil }}, resource: "browser:webbridge:work", wantError: proto.DEVICE_UNAVAILABLE},
		{name: "browser without interactive session", probe: &Probe{SessionState: func() (sessionState, error) { return sessionState{ID: 0}, nil }}, resource: "browser:webbridge:work", wantError: proto.DEVICE_UNAVAILABLE},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			n, err := New(Config{GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1", Probe: tc.probe})
			if err != nil {
				t.Fatal(err)
			}
			snap := n.evaluate()
			if snap.DesktopOnly != tc.wantOnly {
				t.Fatalf("DesktopOnly=%t, want %t (snap=%+v)", snap.DesktopOnly, tc.wantOnly, snap)
			}
			err = n.checkDeviceReady(tc.resource)
			if tc.wantError == "" && err != nil {
				t.Fatalf("checkDeviceReady(%q) = %v, want nil", tc.resource, err)
			}
			if tc.wantError != "" && (err == nil || !strings.HasPrefix(err.Error(), tc.wantError)) {
				t.Fatalf("checkDeviceReady(%q) = %v, want %s", tc.resource, err, tc.wantError)
			}
		})
	}
}

type countedMobileHealthInvoker struct {
	calls     atomic.Int64
	healthErr error
}

func (*countedMobileHealthInvoker) Invoke(string, []byte) ([]byte, error) { return []byte(`{}`), nil }

func (i *countedMobileHealthInvoker) Health() error {
	i.calls.Add(1)
	return i.healthErr
}

func TestDesktopOnlyMobileReadinessChecksOwnHealth(t *testing.T) {
	resources := []string{"ios-sim", "android-emu", "android-phone", "android-phone:usb-1"}
	desktopFailures := []struct {
		err    error
		status string
	}{
		{err: proto.NewError(proto.TOOL_UNAVAILABLE, "agent-desktop unavailable"), status: proto.DeviceToolUnavailable},
		{err: proto.NewError(proto.PERMISSION_MISSING, "agent-desktop permission missing"), status: proto.DevicePermissionMissing},
	}
	for _, resource := range resources {
		for _, desktopFailure := range desktopFailures {
			failureCode := desktopFailure.err.(*proto.Error).Code
			t.Run(resource+"/"+failureCode, func(t *testing.T) {
				inv := &countedMobileHealthInvoker{}
				n, err := New(Config{
					GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1",
					Probe: &Probe{
						SessionState:  func() (sessionState, error) { return sessionState{ID: 1, Interactive: true}, nil },
						DesktopHealth: func() error { return desktopFailure.err },
					},
					Adapters: map[string]Invoker{resource: inv},
				})
				if err != nil {
					t.Fatal(err)
				}
				if snap := n.evaluate(); !snap.DesktopOnly || snap.Status != desktopFailure.status {
					t.Fatalf("device probe=%+v, want DesktopOnly with status %s", snap, desktopFailure.status)
				}
				if err := n.checkDeviceReady(resource); err != nil {
					t.Fatalf("checkDeviceReady(%q)=%v, want independent health success", resource, err)
				}
				if got := inv.calls.Load(); got != 1 {
					t.Fatalf("resource Health calls=%d want 1", got)
				}
				inv.healthErr = proto.NewError(proto.TOOL_UNAVAILABLE, "mobile resource unavailable")
				if err := n.checkDeviceReady(resource); !proto.Is(err, proto.TOOL_UNAVAILABLE) {
					t.Fatalf("checkDeviceReady(%q)=%v, want TOOL_UNAVAILABLE from resource Health", resource, err)
				}
				if got := inv.calls.Load(); got != 2 {
					t.Fatalf("resource Health calls=%d want 2", got)
				}
			})
		}
	}
}

func TestDesktopOnlyReclaimHealthIsResourceScoped(t *testing.T) {
	cases := []struct {
		name      string
		probe     *Probe
		resources []string
		wantState string
		wantError string
		wantFails []string
	}{
		{name: "tool unavailable browser", probe: &Probe{DesktopHealth: func() error { return proto.NewError(proto.TOOL_UNAVAILABLE, "surface_read") }}, resources: []string{"browser:webbridge:work"}, wantState: proto.ReclaimOK},
		{name: "tool unavailable mixed", probe: &Probe{DesktopHealth: func() error { return proto.NewError(proto.TOOL_UNAVAILABLE, "surface_read") }}, resources: []string{"desktop:agent-desktop", "browser:webbridge:work", "exec"}, wantState: proto.ReclaimOK, wantError: "surface_read", wantFails: []string{"desktop:agent-desktop"}},
		{name: "permission missing browser", probe: &Probe{DesktopHealth: func() error { return proto.NewError(proto.PERMISSION_MISSING, "permissions unavailable") }}, resources: []string{"browser:webbridge:work"}, wantState: proto.ReclaimOK},
		{name: "permission missing mixed", probe: &Probe{DesktopHealth: func() error { return proto.NewError(proto.PERMISSION_MISSING, "permissions unavailable") }}, resources: []string{"desktop:agent-desktop", "browser:webbridge:work", "exec"}, wantState: proto.ReclaimOK, wantError: "permissions unavailable", wantFails: []string{"desktop:agent-desktop"}},
		{name: "locked browser", probe: &Probe{Locked: func() (bool, error) { return true, nil }}, resources: []string{"browser:webbridge:work"}, wantState: proto.ReclaimDraining, wantError: "screen locked"},
		{name: "desktop only does not fail desktop:cua", probe: &Probe{DesktopHealth: func() error { return proto.NewError(proto.TOOL_UNAVAILABLE, "surface_read") }}, resources: []string{"desktop:cua", "browser:webbridge:work"}, wantState: proto.ReclaimOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			n, err := New(Config{GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1", Probe: tc.probe})
			if err != nil {
				t.Fatal(err)
			}
			status, reason, failed := n.healthCheck(tc.resources)
			if status != tc.wantState || (tc.wantError == "" && reason != "") || (tc.wantError != "" && !strings.Contains(reason, tc.wantError)) || !slices.Equal(failed, tc.wantFails) {
				t.Fatalf("healthCheck(%v)=(%q,%q,%v), want=(%q, error containing %q, %v)", tc.resources, status, reason, failed, tc.wantState, tc.wantError, tc.wantFails)
			}
		})
	}
}

func TestHealthFailureStatusClassification(t *testing.T) {
	n, err := New(Config{
		GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1",
		Probe: &Probe{DesktopHealth: func() error {
			return proto.NewError(proto.PERMISSION_MISSING, "list-windows failed")
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := n.handleCall(proto.WSMessage{
		CallID: "c1", DispatchID: "d1", LeaseID: "L1", Resource: "echo", Tool: "echo",
		Params: json.RawMessage(`{}`),
	})
	if !strings.HasPrefix(got.Error, proto.PERMISSION_MISSING) {
		t.Fatalf("got=%+v", got)
	}
	timeout := (&Probe{SessionState: func() (sessionState, error) { return sessionState{ID: 1, Interactive: true}, nil }, DesktopHealth: func() error { return proto.NewError(proto.TOOL_UNAVAILABLE, "upstream TIMEOUT") }}).Evaluate()
	if timeout.Status != proto.DeviceToolUnavailable {
		t.Fatalf("timeout status = %q, want %q", timeout.Status, proto.DeviceToolUnavailable)
	}
}

func TestStatusMessageLocked(t *testing.T) {
	n, err := New(Config{
		GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1",
		Probe: &Probe{Locked: func() (bool, error) { return true, nil }},
	})
	if err != nil {
		t.Fatal(err)
	}
	msg := n.statusMessage()
	if msg.Type != proto.WSDeviceStatus || msg.Status != proto.DeviceLocked || msg.DesktopOnly {
		t.Fatalf("msg=%+v", msg)
	}
}

func TestLockedStatusDoesNotMarkDesktopUnready(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "agent-desktop")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nprintf '%s\\n' '{\"ok\":true,\"data\":[]}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	n, err := New(Config{
		GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1",
		DesktopBin: bin, EnableEcho: true,
		Probe: &Probe{Locked: func() (bool, error) { return true, nil }},
	})
	if err != nil {
		t.Fatal(err)
	}
	msg := n.statusMessage()
	if msg.Status != proto.DeviceLocked {
		t.Fatalf("status=%q want locked", msg.Status)
	}
	for _, item := range msg.ResourceReadiness {
		if item.Resource == "desktop:agent-desktop" && !item.Ready {
			t.Fatalf("locked desktop leaked into resource_readiness: %+v", item)
		}
	}
}

func TestMissingDesktopBinToolUnavailable(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "no-agent-desktop")
	n, err := New(Config{
		GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1",
		DesktopBin: missing,
	})
	if err != nil {
		t.Fatal(err)
	}
	msg := n.statusMessage()
	if msg.Status != proto.DeviceToolUnavailable {
		t.Fatalf("status=%s want tool_unavailable msg=%+v", msg.Status, msg)
	}
	got := n.handleCall(proto.WSMessage{
		CallID: "c1", DispatchID: "d1", LeaseID: "L1", Resource: "desktop:agent-desktop", Tool: "list-windows",
		Params: json.RawMessage(`{}`),
	})
	if !strings.HasPrefix(got.Error, proto.TOOL_UNAVAILABLE) {
		t.Fatalf("got=%+v", got)
	}
}

func TestStatusLoopStopsAfterWriteFailure(t *testing.T) {
	ticks, writes := make(chan struct{}, 1), make(chan struct{}, 2)
	ctx, cancel := context.WithCancel(context.Background())
	n := &Node{cfg: Config{Device: "mac1", StatusTicks: ticks}}
	done := make(chan struct{})
	go func() {
		n.statusLoop(ctx, func(proto.WSMessage) error { writes <- struct{}{}; return errors.New("closed") })
		close(done)
	}()
	defer func() { cancel(); <-done }()
	<-writes
	ticks <- struct{}{}
	select {
	case <-writes:
		t.Fatal("status loop wrote again after write failure")
	case <-done:
	}
}

func TestServeStopsStatusLoopAcrossReconnects(t *testing.T) {
	ticks := make(chan struct{})
	var probes atomic.Int64
	n := &Node{cfg: Config{Device: "mac1", StatusTicks: ticks,
		Probe: &Probe{Locked: func() (bool, error) { probes.Add(1); return false, nil }}}}
	for i := 0; i < 3; i++ {
		client, conn := newStatusLoopTestConns(t)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		done := make(chan struct{})
		go func() { _ = n.serve(ctx, conn, func(m proto.WSMessage) error { return writeWS(conn, m) }); close(done) }()
		readStatus := func() {
			ctx, stop := context.WithTimeout(context.Background(), 2*time.Second)
			defer stop()
			var msg proto.WSMessage
			if err := readWS(ctx, client, &msg); err != nil {
				t.Fatal(err)
			}
			if msg.Type != proto.WSDeviceStatus {
				t.Fatalf("message type = %q", msg.Type)
			}
		}
		readStatus()
		before := probes.Load()
		ticks <- struct{}{}
		readStatus()
		if got := probes.Load(); got != before+1 {
			t.Fatalf("one tick probed %d times, want 1", got-before)
		}
		_ = client.CloseNow()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("serve did not return after disconnect")
		}
		select {
		case ticks <- struct{}{}:
			t.Fatal("status loop consumed tick after serve returned")
		default:
		}
	}
}

func TestSessionReportsGatewayRequestedReadinessAfterUnlock(t *testing.T) {
	accepted := make(chan *websocket.Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err == nil {
			accepted <- conn
		}
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ticks := make(chan struct{}, 1)
	var locked atomic.Bool
	locked.Store(true)
	n, err := New(Config{
		GatewayURL: srv.URL, Token: "t", Device: "mac1", DataDir: t.TempDir(), StatusTicks: ticks,
		Adapters: map[string]Invoker{lease.ResourceDesktop: &countingInv{}, "desktop:cua": &recoveringHealthInvoker{}, "android-phone": &countingInv{}},
		Probe: &Probe{
			SessionState:  func() (sessionState, error) { return sessionState{Interactive: true}, nil },
			Locked:        func() (bool, error) { return locked.Load(), nil },
			DesktopHealth: func() error { return nil },
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); _ = n.session(ctx) }()
	defer func() { cancel(); <-done }()
	var conn *websocket.Conn
	select {
	case conn = <-accepted:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	defer conn.CloseNow()
	read := func() proto.WSMessage {
		t.Helper()
		var msg proto.WSMessage
		if err := readWS(ctx, conn, &msg); err != nil {
			t.Fatal(err)
		}
		return msg
	}
	hello := read()
	if hello.Type != "hello" || hello.ProtocolVersion != "5" || hello.BootID == "" || len(hello.ResourceReadiness) != 0 {
		t.Fatalf("new node hello=%+v, want v5 with no startup failures", hello)
	}
	// 同一真实 hello_ok 形状里，桌面有设备级探活，手机没有 Health；未提示的 cua 也不能出现在回帧。
	hints := []byte(`{"type":"hello_ok","protocol_version":"5","resource_readiness":[{"resource":"android-phone","ready":false},{"resource":"desktop:agent-desktop","ready":false}]}`)
	if err := conn.Write(ctx, websocket.MessageText, hints); err != nil {
		t.Fatal(err)
	}
	assertStatus := func(status string) []proto.ResourceReadiness {
		t.Helper()
		msg := read()
		if msg.Type != proto.WSDeviceStatus || msg.Status != status || msg.BootID != hello.BootID {
			t.Fatalf("status frame=%+v, want %s on new boot %s", msg, status, hello.BootID)
		}
		return msg.ResourceReadiness
	}
	if got := assertStatus(proto.DeviceLocked); len(got) != 0 {
		t.Fatalf("locked readiness=%+v, want no resource proof", got)
	}
	locked.Store(false)
	ticks <- struct{}{}
	proof := assertStatus(proto.DeviceOnline)
	if len(proof) != 1 || proof[0].Resource != lease.ResourceDesktop || !proof[0].Ready || proof[0].Seq <= 0 {
		t.Fatalf("unlock readiness=%+v, want only ready desktop for this boot", proof)
	}
	ticks <- struct{}{}
	if got := assertStatus(proto.DeviceOnline); len(got) != 0 {
		t.Fatalf("readiness after proof=%+v, want no duplicate", got)
	}

	// 网关落库失败的真实回包边界由 TestReadyDeleteFailureClosesSessionAndReissuesHint 锁住。
	// 同一个进程重连收到提示，必须重新探活，而不是沿用“已发过”的本地记录。
	if err := conn.Close(websocket.StatusInternalError, "resource readiness failed"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	done = make(chan struct{})
	go func() { defer close(done); _ = n.session(ctx) }()
	select {
	case conn = <-accepted:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	defer conn.CloseNow()
	if nextHello := read(); nextHello.Type != "hello" || nextHello.BootID != hello.BootID {
		t.Fatalf("reconnect hello=%+v, want same boot %s", nextHello, hello.BootID)
	}
	if err := conn.Write(ctx, websocket.MessageText, hints); err != nil {
		t.Fatal(err)
	}
	got := assertStatus(proto.DeviceOnline)
	if len(got) != 1 || got[0].Resource != lease.ResourceDesktop || !got[0].Ready || got[0].Seq <= proof[0].Seq {
		t.Fatalf("reconnect readiness=%+v, want fresh desktop proof after seq %d", got, proof[0].Seq)
	}
}

func newStatusLoopTestConns(t *testing.T) (*websocket.Conn, *websocket.Conn) {
	accepted := make(chan *websocket.Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err == nil {
			accepted <- conn
		}
	}))
	t.Cleanup(srv.Close)
	client, _, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	return client, <-accepted
}

func TestNilProbeStatusDoesNotPanic(t *testing.T) {
	ticks := make(chan struct{}, 1)
	n, err := New(Config{
		GatewayURL:  "http://127.0.0.1:1",
		Token:       "t",
		Device:      "mac1",
		StatusTicks: ticks,
	})
	if err != nil {
		t.Fatal(err)
	}
	if n.cfg.Probe != nil {
		t.Fatal("probe should stay nil when desktop is not enabled")
	}
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("nil probe panicked: %v", r)
		}
	}()
	snap := n.evaluate()
	if snap.Status != proto.DeviceOnline {
		t.Fatalf("snap=%+v", snap)
	}
	msg := n.statusMessage()
	if msg.Status != proto.DeviceOnline {
		t.Fatalf("msg=%+v", msg)
	}
	if err := n.checkDeviceReady("echo"); err != nil {
		t.Fatalf("ready: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		n.statusLoop(ctx, func(proto.WSMessage) error { return nil })
		close(done)
	}()
	ticks <- struct{}{}
	cancel()
	<-done
}
