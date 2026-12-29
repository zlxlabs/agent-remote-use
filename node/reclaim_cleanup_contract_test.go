package node

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/adapter/desktop"
	"github.com/zlxlabs/agent-remote-use/adapter/echo"
	"github.com/zlxlabs/agent-remote-use/proto"
)

type undeclaredCleanupTestInvoker struct{}

func (undeclaredCleanupTestInvoker) Invoke(string, []byte) ([]byte, error) { return nil, nil }

func TestCleanupResourceAcceptsExplicitNoSessionCleanup(t *testing.T) {
	for _, tc := range []struct {
		name     string
		resource string
		inv      Invoker
	}{
		{name: "echo", resource: "echo", inv: &echo.Adapter{}},
		{name: "desktop", resource: "desktop:agent-desktop", inv: desktop.New(desktop.Config{})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exempt, ok := tc.inv.(NoSessionCleanup)
			if !ok || strings.TrimSpace(exempt.NoSessionCleanupReason()) == "" {
				t.Fatalf("%T must explicitly declare a non-empty no-cleanup reason", tc.inv)
			}
			n := &Node{inv: map[string]Invoker{tc.resource: tc.inv}}
			if err := n.cleanupResource("lease-test", tc.resource); err != nil {
				t.Fatalf("cleanupResource() error=%v, want explicit exemption to pass", err)
			}
		})
	}
}

// TestReclaimResourceLostQuarantines verifies the terminal result on the wire.
func TestReclaimResourceLostQuarantines(t *testing.T) {
	for _, reason := range []string{proto.ReclaimResourceLost, proto.ReclaimRelease} {
		t.Run(reason, func(t *testing.T) {
			n, err := New(Config{
				GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "mac1",
				Adapters: map[string]Invoker{"echo": &echo.Adapter{}},
			})
			if err != nil {
				t.Fatal(err)
			}
			n.applyLease(proto.WSMessage{
				Type: proto.WSLeaseUpdate, Op: "grant",
				Lease: &proto.LeaseWire{ID: "L_lost", Device: "mac1", Resources: []string{"echo"}, Seq: 1, RemainingMillis: 60_000},
			})
			result := make(chan proto.WSMessage, 1)
			n.runReclaim(proto.WSMessage{
				Type: proto.WSReclaim, LeaseID: "L_lost", Device: "mac1",
				LeaseResources: []string{"echo"}, Reason: reason,
			}, func(msg proto.WSMessage) error {
				result <- msg
				return nil
			})
			got := <-result
			wantStatus, wantError := proto.ReclaimOK, ""
			lost := reason == proto.ReclaimResourceLost
			if lost {
				wantStatus, wantError = proto.ReclaimQuarantine, "active session lost for resource"
			}
			if got.Status != wantStatus || got.Error != wantError {
				t.Fatalf("reason %s: got %s/%q, want %s/%q", reason, got.Status, got.Error, wantStatus, wantError)
			}
			if got.Op != reason {
				t.Fatalf("reclaim result must echo the lost reason %q, got op=%q", reason, got.Op)
			}
			payload, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(payload, []byte(`"op":"`+reason+`"`)) || !bytes.Contains(payload, []byte(fmt.Sprintf(`"actor_possible":%t`, lost))) {
				t.Fatalf("wire JSON must carry op=%s and actor_possible=%t, got %s", reason, lost, payload)
			}
		})
	}
}
