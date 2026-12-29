package node

import (
	"context"
	"encoding/json"
	"errors"
	"io"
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
	item := desktopReadiness(t, msg)
	if msg.Status != proto.DeviceOnline || item.Ready || !strings.Contains(item.Reason, wantReason) {
		t.Fatalf("node status = %+v, want online with unready desktop reason %q", msg, wantReason)
	}
	code := proto.TOOL_UNAVAILABLE
	if wantStatus == proto.DevicePermissionMissing {
		code = proto.PERMISSION_MISSING
	}
	if err := n.checkDeviceReady(lease.ResourceDesktop); !proto.Is(err, code) {
		t.Fatalf("desktop call gate = %v, want %s", err, code)
	}
	argv, err := os.ReadFile(argvLog)
	if err != nil {
		t.Fatal(err)
	}
	if string(argv) != "list-windows\nlist-windows\n" {
		t.Fatalf("actual probe argv = %q, want one probe each for status and call", argv)
	}
}

func desktopReadiness(t *testing.T, msg proto.WSMessage) proto.ResourceReadiness {
	t.Helper()
	for _, item := range msg.ResourceReadiness {
		if item.Resource == lease.ResourceDesktop && item.Seq > 0 {
			return item
		}
	}
	t.Fatalf("frame missing sequenced agent-desktop readiness: %+v", msg)
	return proto.ResourceReadiness{}
}

func TestDesktopFailureIsResourceScoped(t *testing.T) {
	cases := []struct {
		name       string
		probe      *Probe
		resource   string
		wantError  string
		wantStatus string
	}{
		{name: "browser after desktop failure", probe: &Probe{DesktopHealth: func() error { return proto.NewError(proto.TOOL_UNAVAILABLE, "surface_read") }}, resource: "browser:webbridge:work", wantStatus: proto.DeviceOnline},
		{name: "desktop after desktop failure", probe: &Probe{DesktopHealth: func() error { return proto.NewError(proto.TOOL_UNAVAILABLE, "surface_read") }}, resource: "desktop:agent-desktop", wantError: proto.TOOL_UNAVAILABLE, wantStatus: proto.DeviceOnline},
		{name: "exec after desktop failure", probe: &Probe{DesktopHealth: func() error { return proto.NewError(proto.TOOL_UNAVAILABLE, "surface_read") }}, resource: "exec", wantStatus: proto.DeviceOnline},
		{name: "other resource after desktop failure", probe: &Probe{DesktopHealth: func() error { return proto.NewError(proto.TOOL_UNAVAILABLE, "surface_read") }}, resource: "echo", wantStatus: proto.DeviceOnline},
		{name: "desktop:cua after desktop failure", probe: &Probe{DesktopHealth: func() error { return proto.NewError(proto.TOOL_UNAVAILABLE, "surface_read") }}, resource: "desktop:cua", wantStatus: proto.DeviceOnline},
		{name: "browser while locked", probe: &Probe{Locked: func() (bool, error) { return true, nil }}, resource: "browser:webbridge:work", wantError: proto.DEVICE_UNAVAILABLE, wantStatus: proto.DeviceLocked},
		{name: "browser without interactive session", probe: &Probe{SessionState: func() (sessionState, error) { return sessionState{ID: 0}, nil }}, resource: "browser:webbridge:work", wantError: proto.DEVICE_UNAVAILABLE, wantStatus: proto.DevicePermissionMissing},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			n, err := New(Config{GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1", Probe: tc.probe})
			if err != nil {
				t.Fatal(err)
			}
			snap := n.evaluate()
			if snap.Status != tc.wantStatus {
				t.Fatalf("device status=%s, want %s", snap.Status, tc.wantStatus)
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

type monitoredReadinessTestInvoker struct{ countedMobileHealthInvoker }

func (i *monitoredReadinessTestInvoker) ReadinessGroup() any { return i }

func TestBrowserStillChecksMonitoredHealth(t *testing.T) {
	const resource = "browser:webbridge:work"
	inv := &monitoredReadinessTestInvoker{countedMobileHealthInvoker{healthErr: proto.NewError(proto.TOOL_UNAVAILABLE, "browser daemon down")}}
	n, err := New(Config{
		GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1",
		Adapters: map[string]Invoker{resource: inv},
		Probe: &Probe{
			SessionState:  func() (sessionState, error) { return sessionState{Interactive: true}, nil },
			DesktopHealth: func() error { return proto.NewError(proto.PERMISSION_MISSING, "desktop unavailable") },
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := n.checkDeviceReady(resource); err != inv.healthErr || inv.calls.Load() != 1 {
		t.Fatalf("browser admission=%v, probes=%d, want its own Health failure", err, inv.calls.Load())
	}
	status, reason, failed := n.healthCheck([]string{resource})
	if status != proto.ReclaimOK || !slices.Equal(failed, []string{resource}) || !strings.Contains(reason, "browser daemon down") || inv.calls.Load() != 2 {
		t.Fatalf("browser reclaim health=%s/%s/%v, probes=%d; want its own Health failure", status, reason, failed, inv.calls.Load())
	}
	inv.healthErr = nil
	if err := n.checkDeviceReady(resource); err != nil || inv.calls.Load() != 3 {
		t.Fatalf("browser admission after repair=%v, probes=%d", err, inv.calls.Load())
	}
	if status, reason, failed := n.healthCheck([]string{resource}); status != proto.ReclaimOK || reason != "" || len(failed) != 0 || inv.calls.Load() != 4 {
		t.Fatalf("browser reclaim health after repair=%s/%s/%v, probes=%d", status, reason, failed, inv.calls.Load())
	}
}

func TestMobileReadinessChecksOwnHealth(t *testing.T) {
	resources := []string{"ios-sim", "android-emu", "android-phone", "android-phone:usb-1"}
	desktopFailures := []*proto.Error{
		proto.NewError(proto.TOOL_UNAVAILABLE, "agent-desktop unavailable"),
		proto.NewError(proto.PERMISSION_MISSING, "agent-desktop permission missing"),
	}
	for _, resource := range resources {
		for _, desktopFailure := range desktopFailures {
			t.Run(resource+"/"+desktopFailure.Code, func(t *testing.T) {
				inv := &countedMobileHealthInvoker{}
				n, err := New(Config{
					GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1",
					Probe: &Probe{
						SessionState:  func() (sessionState, error) { return sessionState{ID: 1, Interactive: true}, nil },
						DesktopHealth: func() error { return desktopFailure },
					},
					Adapters: map[string]Invoker{resource: inv},
				})
				if err != nil {
					t.Fatal(err)
				}
				if snap := n.evaluate(); snap.Status != proto.DeviceOnline {
					t.Fatalf("device probe=%+v, want online", snap)
				}
				if err := n.checkDeviceReady(lease.ResourceDesktop); !proto.Is(err, desktopFailure.Code) {
					t.Fatalf("desktop readiness=%v, want %s", err, desktopFailure.Code)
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

func TestReclaimHealthIsResourceScoped(t *testing.T) {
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
		CallID: "c1", DispatchID: "d1", LeaseID: "L1", Resource: lease.ResourceDesktop, Tool: "echo", Params: json.RawMessage(`{}`),
	})
	if !strings.HasPrefix(got.Error, proto.PERMISSION_MISSING) {
		t.Fatalf("got=%+v", got)
	}
	n.cfg.Probe.DesktopHealth = func() error { return proto.NewError(proto.TOOL_UNAVAILABLE, "upstream TIMEOUT") }
	if err := n.checkDeviceReady(lease.ResourceDesktop); !proto.Is(err, proto.TOOL_UNAVAILABLE) {
		t.Fatalf("timeout error = %v, want TOOL_UNAVAILABLE", err)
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
	if msg.Type != proto.WSDeviceStatus || msg.Status != proto.DeviceLocked {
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
	if item := desktopReadiness(t, msg); msg.Status != proto.DeviceOnline || item.Ready || item.Reason == "" {
		t.Fatalf("missing desktop binary must mark only desktop unready with a reason: %+v", msg)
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
	cua := &recoveringHealthInvoker{}
	n, err := New(Config{
		GatewayURL: srv.URL, Token: "t", Device: "mac1", DataDir: t.TempDir(), StatusTicks: ticks,
		Adapters: map[string]Invoker{lease.ResourceDesktop: &countingInv{}, "desktop:cua": cua, "android-phone": &countingInv{}},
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
	if hello.Type != "hello" || hello.ProtocolVersion != proto.ProtocolVersion || hello.BootID == "" || len(hello.ResourceReadiness) != 0 {
		t.Fatalf("new node hello=%+v, want current protocol and no startup failures", hello)
	}
	// 同一真实 hello_ok 形状里，桌面有设备级探活，手机没有 Health；未提示的 cua 也不能出现在回帧。
	hints := []byte(`{"type":"hello_ok","protocol_version":"` + proto.ProtocolVersion + `","resource_readiness":[{"resource":"android-phone","ready":false},{"resource":"desktop:agent-desktop","ready":false}]}`)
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
	if got := assertStatus(proto.DeviceOnline); len(got) != 1 || got[0].Resource != lease.ResourceDesktop || !got[0].Ready || got[0].Seq <= proof[0].Seq {
		t.Fatalf("readiness after proof=%+v, want only continuous desktop readiness", got)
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
	// 重连前两种资源都待探活，但锁屏时 hello 的 online 占位不能证明桌面就绪。
	locked.Store(true)
	cua.setHealthError(proto.NewError(proto.TOOL_UNAVAILABLE, "cua health failed"))
	seq := n.nextReadinessSeq()
	n.rememberReadiness(lease.ResourceDesktop, seq, true)
	n.rememberReadiness("desktop:cua", seq, true)
	done = make(chan struct{})
	go func() { defer close(done); _ = n.session(ctx) }()
	select {
	case conn = <-accepted:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	defer conn.CloseNow()
	nextHello := read()
	if nextHello.Type != "hello" || nextHello.BootID != hello.BootID {
		t.Fatalf("reconnect hello=%+v, want same boot %s", nextHello, hello.BootID)
	}
	items := nextHello.ResourceReadiness
	if len(items) != 1 || items[0].Resource != "desktop:cua" || items[0].Ready || items[0].Reason != "cua health failed" || items[0].Seq <= seq {
		t.Fatalf("locked reconnect hello readiness=%+v, want only fresh cua failure", items)
	}
	locked.Store(false)
	cua.setHealthError(nil)
	if err := conn.Write(ctx, websocket.MessageText, hints); err != nil {
		t.Fatal(err)
	}
	got := assertStatus(proto.DeviceOnline)
	if len(got) != 2 || got[0].Resource != lease.ResourceDesktop || !got[0].Ready || got[0].Seq <= proof[0].Seq ||
		got[1].Resource != "desktop:cua" || !got[1].Ready || got[1].Seq <= items[0].Seq {
		t.Fatalf("reconnect readiness=%+v, want fresh desktop and cua proofs", got)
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

// The real slot invokers share a daemon and therefore one HTTP probe per frame.
type readinessTransport struct {
	calls     atomic.Int64
	connected atomic.Bool
	block     atomic.Bool
}

func (p *readinessTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	p.calls.Add(1)
	if p.block.Load() {
		<-r.Context().Done()
		return nil, r.Context().Err()
	}
	body := `{"running":true,"extension_connected":false}`
	if p.connected.Load() {
		body = `{"running":true,"extension_connected":true}`
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
}

func waitReadyWebBridgeFixture(t *testing.T, a *webbridge.Adapter, p *readinessTransport) {
	t.Helper()
	p.connected.Store(true)
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := a.Health()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("WebBridge fixture not ready: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestReadinessNotificationPushesWithoutDesktopProbe(t *testing.T) {
	p := &readinessTransport{}
	a, err := webbridge.New(webbridge.Config{DataDir: t.TempDir(), Profile: webbridge.Profile{Name: "work", Command: "/bin/sh", Args: []string{"-c", "exec sleep 60", "upstream", "--addr", "127.0.0.1:{port}"}}, Client: &http.Client{Transport: p}, CheckInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Start(); err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	waitReadyWebBridgeFixture(t, a, p)
	p.connected.Store(false)
	var checks atomic.Int64
	n, err := New(Config{GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1", Probe: &Probe{SessionState: func() (sessionState, error) { return sessionState{ID: 1, Interactive: true}, nil }, DesktopHealth: func() error { checks.Add(1); return nil }}, Adapters: map[string]Invoker{lease.ResourceDesktop: &countingInv{}, "browser:webbridge:work": webbridge.OpenSlots(a)[0]}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	frames := make(chan proto.WSMessage, 10)
	go n.statusLoop(ctx, func(m proto.WSMessage) error { frames <- m; return nil })
	initial := <-frames
	if initial.Status != proto.DeviceOnline || checks.Load() != 1 {
		t.Fatalf("initial frame=%+v checks=%d", initial, checks.Load())
	}
	n.rememberResourceVerdicts([]proto.ResourceVerdict{{Resource: lease.ResourceDesktop, Seq: n.nextReadinessSeq(), Clean: proto.CleanProven, Ready: false}})
	baseline := checks.Load()
	p.connected.Store(true)
	for i := 0; i < 3; i++ {
		n.notifyReadinessChange()
		select {
		case m := <-frames:
			if len(m.ResourceReadiness) != 1 || m.ResourceReadiness[0].Resource != "browser:webbridge:work" || !m.ResourceReadiness[0].Ready {
				t.Fatalf("frame: %+v", m)
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatal("notification did not push")
		}
	}
	if checks.Load() != baseline {
		t.Fatalf("desktop probes: before=%d after=%d", baseline, checks.Load())
	}
}

func TestDesktopReadinessSeqLinearizedBeforeEvaluate(t *testing.T) {
	var n *Node
	var reclaimSeq atomic.Int64
	var err error
	n, err = New(Config{
		GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1",
		Adapters: map[string]Invoker{lease.ResourceDesktop: &countingInv{}},
		Probe: &Probe{
			SessionState: func() (sessionState, error) { return sessionState{ID: 1, Interactive: true}, nil },
			DesktopHealth: func() error {
				seq := n.nextReadinessSeq()
				reclaimSeq.Store(seq)
				n.rememberResourceVerdicts([]proto.ResourceVerdict{{
					Resource: lease.ResourceDesktop, Seq: seq, Clean: proto.CleanProven, Ready: false,
				}})
				return nil
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	markPending := func() {
		n.rememberResourceVerdicts([]proto.ResourceVerdict{{
			Resource: lease.ResourceDesktop, Seq: n.nextReadinessSeq(), Clean: proto.CleanProven, Ready: false,
		}})
	}
	assertBefore := func(label string, msg proto.WSMessage) {
		t.Helper()
		wantAfter := reclaimSeq.Load()
		if wantAfter == 0 {
			t.Fatalf("%s: DesktopHealth was not called", label)
		}
		for _, item := range msg.ResourceReadiness {
			if item.Resource == lease.ResourceDesktop {
				if item.Seq >= wantAfter {
					t.Fatalf("%s: desktop readiness seq=%d must be < concurrent reclaim seq=%d", label, item.Seq, wantAfter)
				}
				return
			}
		}
		t.Fatalf("%s: missing desktop readiness item in %+v", label, msg.ResourceReadiness)
	}

	markPending()
	reclaimSeq.Store(0)
	assertBefore("statusMessage", n.statusMessage())

	markPending()
	reclaimSeq.Store(0)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	frames := make(chan proto.WSMessage, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		n.statusLoop(ctx, func(m proto.WSMessage) error {
			frames <- m
			cancel()
			return nil
		})
	}()
	msg := <-frames
	<-done
	assertBefore("statusLoop", msg)
	if !n.shouldProbeReadiness(lease.ResourceDesktop) {
		t.Fatal("stale desktop readiness frame cleared pending reclaim probe")
	}
}

func TestContinuousReadinessReportsEveryFrameOncePerProfile(t *testing.T) {
	p := &readinessTransport{}
	slots := 4
	a, err := webbridge.New(webbridge.Config{DataDir: t.TempDir(), Profile: webbridge.Profile{Name: "work", Command: "/bin/sh", Args: []string{"-c", "exec sleep 60", "upstream", "--addr", "127.0.0.1:{port}"}, Slots: &slots}, Client: &http.Client{Transport: p}, CheckInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Start(); err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	waitReadyWebBridgeFixture(t, a, p)
	adapters := map[string]Invoker{}
	for _, slot := range webbridge.OpenSlots(a) {
		adapters[slot.Resource()] = slot
	}
	n, err := New(Config{GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1", Adapters: adapters})
	if err != nil {
		t.Fatal(err)
	}
	p.calls.Store(0)
	for frame := 0; frame < 3; frame++ {
		p.connected.Store(frame == 1)
		items := n.statusMessage().ResourceReadiness
		if len(items) != 4 || p.calls.Load() != int64(frame+1) {
			t.Fatalf("frame %d: items=%+v calls=%d", frame, items, p.calls.Load())
		}
		for _, item := range items {
			if item.Ready != (frame == 1) || (frame != 1 && !strings.Contains(item.Reason, "extension is not connected")) {
				t.Fatalf("frame %d: item=%+v", frame, item)
			}
		}
		n.recordReadinessFrame(items)
	}
}

func TestHelloReportsTimedOutWebBridgeProbe(t *testing.T) {
	p := &readinessTransport{}
	a, err := webbridge.New(webbridge.Config{DataDir: t.TempDir(), Profile: webbridge.Profile{Name: "work", Command: "/bin/sh", Args: []string{"-c", "exec sleep 60", "upstream", "--addr", "127.0.0.1:{port}"}}, Client: &http.Client{Transport: p}, CheckInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Start(); err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	waitReadyWebBridgeFixture(t, a, p)
	p.block.Store(true)
	accepted := make(chan *websocket.Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err == nil {
			accepted <- conn
		}
	}))
	defer srv.Close()
	n, err := New(Config{GatewayURL: srv.URL, Token: "t", Device: "mac1", Adapters: map[string]Invoker{"browser:webbridge:work": webbridge.OpenSlots(a)[0]}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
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
	var hello proto.WSMessage
	if err := readWS(ctx, conn, &hello); err != nil {
		t.Fatal(err)
	}
	if hello.Type != "hello" || len(hello.ResourceReadiness) != 1 || hello.ResourceReadiness[0].Ready || !strings.Contains(hello.ResourceReadiness[0].Reason, "deadline exceeded") {
		t.Fatalf("hello=%+v", hello)
	}
}
