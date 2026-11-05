package node

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sync/atomic"
	"testing"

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
	if got.Status != proto.CallFailed || got.Error != proto.DEVICE_UNAVAILABLE {
		t.Fatalf("got=%+v", got)
	}
	if inv.n.Load() != 0 {
		t.Fatal("upstream invoked while locked")
	}
}

func TestSession0UnavailableIgnoresEmptyList(t *testing.T) {
	inv := &countingInv{}
	n, err := New(Config{
		GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "win1",
		Probe: &Probe{
			GOOS:          "windows",
			SessionID:     func() (uint32, error) { return 0, nil },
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
	if got.Error != proto.DEVICE_UNAVAILABLE {
		t.Fatalf("got=%+v", got)
	}
	if inv.n.Load() != 0 {
		t.Fatal("empty window list treated as success")
	}

	n.cfg.Probe = &Probe{
		GOOS:          "windows",
		SessionID:     func() (uint32, error) { return 1, nil },
		DesktopHealth: func() error { return nil },
	}
	if err := n.checkDeviceReady(); err != nil {
		t.Fatalf("interactive session with empty list should not fail session-0 check: %v", err)
	}
}

func TestRejectAgentSession(t *testing.T) {
	n, err := New(Config{
		GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1",
		Adapters: map[string]Invoker{"desktop": &countingInv{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := n.handleCall(proto.WSMessage{
		CallID: "c1", DispatchID: "d1", LeaseID: "L1", Resource: "desktop", Tool: "set-value",
		Params: json.RawMessage(`{"session":"stolen","value":"x"}`),
	})
	if got.Error != proto.BAD_REQUEST {
		t.Fatalf("got=%+v", got)
	}
}

func TestHealthFailPermissionMissing(t *testing.T) {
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
	if got.Error != proto.PERMISSION_MISSING {
		t.Fatalf("got=%+v", got)
	}
}

func TestLoopbackOnly(t *testing.T) {
	if !loopbackOnly(nil) || !loopbackOnly([]string{"127.0.0.1:10086"}) {
		t.Fatal("loopback should pass")
	}
	if loopbackOnly([]string{"0.0.0.0:10086"}) || loopbackOnly([]string{"10.0.0.2:80"}) {
		t.Fatal("non-loopback should fail")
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
		CallID: "c1", DispatchID: "d1", LeaseID: "L1", Resource: "desktop", Tool: "list-windows",
		Params: json.RawMessage(`{}`),
	})
	if got.Error != proto.TOOL_UNAVAILABLE {
		t.Fatalf("got=%+v", got)
	}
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
	if err := n.checkDeviceReady(); err != nil {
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
