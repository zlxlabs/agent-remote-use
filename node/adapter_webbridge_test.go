package node

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/adapter/webbridge"
	"github.com/zlxlabs/agent-remote-use/proto"
)

type webBridgeNoopInvoker struct{}

func (webBridgeNoopInvoker) Invoke(string, []byte) ([]byte, error) { return []byte(`{}`), nil }

func TestPartialWebBridgeReclaimKeepsSiblingProfileLease(t *testing.T) {
	n, err := New(Config{
		GatewayURL: "http://127.0.0.1:1",
		Token:      "node-token",
		Device:     "mac1",
		Adapters: map[string]Invoker{
			"browser:webbridge:work":     webBridgeNoopInvoker{},
			"browser:webbridge:personal": webBridgeNoopInvoker{},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	n.applyLease(proto.WSMessage{
		Type: proto.WSLeaseUpdate,
		Op:   "grant",
		Lease: &proto.LeaseWire{
			ID: "L1", Device: "mac1", Seq: 1, RemainingMillis: 60_000,
			Resources: []string{"browser:webbridge:work", "browser:webbridge:personal"},
		},
	})
	result := make(chan proto.WSMessage, 1)
	n.runReclaim(proto.WSMessage{
		Type:      proto.WSReclaim,
		LeaseID:   "L1",
		Device:    "mac1",
		Resources: []string{"browser:webbridge:work"},
		Reason:    proto.ReclaimResourceLost,
	}, func(msg proto.WSMessage) error {
		result <- msg
		return nil
	})
	if got := <-result; got.Status != proto.ReclaimQuarantine || len(got.Resources) != 1 || got.Resources[0] != "browser:webbridge:work" {
		t.Fatalf("partial daemon-loss reclaim result=%+v", got)
	}
	entry, ok := n.lookupLease("L1")
	if !ok || !wireHolds(&entry.wire, "browser:webbridge:personal") || wireHolds(&entry.wire, "browser:webbridge:work") {
		t.Fatalf("remaining lease=%+v, want personal retained and work removed", entry)
	}
}

func TestWebBridgeExternalBindProducesResourceReadinessPayload(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "daemon-started")
	body, err := json.Marshal(map[string]any{"profiles": []any{map[string]any{
		"name": "work", "command": "/bin/sh",
		"args": []string{"-c", "touch " + marker, "upstream", "--addr", "0.0.0.0:{port}"},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, webbridge.ConfigFile), body, 0o600); err != nil {
		t.Fatal(err)
	}
	n, err := New(Config{
		GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1", DataDir: dir,
		Adapters: map[string]Invoker{"echo": webBridgeNoopInvoker{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := n.startAdapters(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("external-bound WebBridge process was launched: stat err=%v", err)
	}
	if err := n.checkDeviceReady("echo"); err != nil {
		t.Fatalf("unrelated resource became unavailable: %v", err)
	}
	if err := n.checkDeviceReady("browser:webbridge:work"); err == nil || !proto.Is(err, proto.TOOL_UNAVAILABLE) {
		t.Fatalf("WebBridge readiness error=%v, want TOOL_UNAVAILABLE", err)
	}

	frame := n.statusMessage()
	payload, err := json.Marshal(frame)
	if err != nil {
		t.Fatal(err)
	}
	var actual proto.WSMessage
	if err := json.Unmarshal(payload, &actual); err != nil {
		t.Fatalf("decode actual serialized device_status payload %s: %v", payload, err)
	}
	if actual.Status != proto.DeviceOnline {
		t.Fatalf("serialized device status=%q want online; payload=%s", actual.Status, payload)
	}
	if len(actual.ResourceReadiness) != 1 {
		t.Fatalf("serialized resource_readiness=%+v want only WebBridge failure; payload=%s", actual.ResourceReadiness, payload)
	}
	item := actual.ResourceReadiness[0]
	if item.Resource != "browser:webbridge:work" || item.Ready || !strings.Contains(item.Reason, "upstream_bind_off_loopback") || strings.Contains(item.Reason, "0.0.0.0") {
		t.Fatalf("serialized WebBridge readiness=%+v, payload=%s", item, payload)
	}
}

func TestAttachWebBridgeRegistersSlotResources(t *testing.T) {
	dir := t.TempDir()
	body, err := json.Marshal(map[string]any{
		"profiles": []any{map[string]any{"name": "work", "command": "fake", "slots": 2}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, webbridge.ConfigFile), body, 0o600); err != nil {
		t.Fatal(err)
	}
	n, err := New(Config{GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1", DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := n.inv["browser:webbridge:work"]; ok {
		t.Fatal("slots=2 must not register browser:webbridge:work")
	}
	for _, resource := range []string{"browser:webbridge:work#1", "browser:webbridge:work#2"} {
		inv, ok := n.inv[resource]
		if !ok {
			t.Fatalf("missing %s", resource)
		}
		declarer, ok := inv.(declSource)
		if !ok || declarer.Decl().Resource != resource || declarer.Decl().Name != "webbridge" {
			t.Fatalf("%s decl=%+v", resource, inv)
		}
	}
}
