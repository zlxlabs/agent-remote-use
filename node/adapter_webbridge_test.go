package node

import (
	"testing"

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
			"browser:work":     webBridgeNoopInvoker{},
			"browser:personal": webBridgeNoopInvoker{},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	n.applyLease(proto.WSMessage{
		Type: proto.WSLeaseUpdate,
		Op:   "grant",
		Lease: &proto.LeaseWire{
			ID:        "L1",
			Device:    "mac1",
			Resources: []string{"browser:work", "browser:personal"},
		},
	})
	result := make(chan proto.WSMessage, 1)
	n.runReclaim(proto.WSMessage{
		Type:      proto.WSReclaim,
		LeaseID:   "L1",
		Device:    "mac1",
		Resources: []string{"browser:work"},
		Reason:    proto.ReclaimWebBridgeLost,
	}, func(msg proto.WSMessage) error {
		result <- msg
		return nil
	})
	if got := <-result; got.Status != proto.ReclaimQuarantine || len(got.Resources) != 1 || got.Resources[0] != "browser:work" {
		t.Fatalf("partial daemon-loss reclaim result=%+v", got)
	}
	entry, ok := n.lookupLease("L1")
	if !ok || !wireHolds(&entry.wire, "browser:personal") || wireHolds(&entry.wire, "browser:work") {
		t.Fatalf("remaining lease=%+v, want personal retained and work removed", entry)
	}
}
