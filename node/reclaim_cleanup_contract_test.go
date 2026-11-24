package node

import (
	"bytes"
	"encoding/json"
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

// 活跃会话丢失原因通用化：新原因 resource_lost 与旧原因 webbridge_lost
// （旧节点/历史消息）都触发隔离并回显默认错误文案；回包经真实 JSON 编码后
// 旧常量字节仍在（跨发布边界兼容）。改坏 runReclaim 的原因匹配（只认旧值
// 或漏旧值）或默认文案会红。
func TestReclaimLostReasonsQuarantine(t *testing.T) {
	for _, reason := range []string{proto.ReclaimResourceLost, proto.ReclaimWebBridgeLost} {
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
				Lease: &proto.LeaseWire{ID: "L_lost", Device: "mac1", Resources: []string{"echo"}},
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
			if got.Status != proto.ReclaimQuarantine || got.Error != "active session lost for resource" {
				t.Fatalf("lost reason %s want quarantined with default message, got status=%s error=%q", reason, got.Status, got.Error)
			}
			if got.Op != reason {
				t.Fatalf("reclaim result must echo the lost reason %q, got op=%q", reason, got.Op)
			}
			payload, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(payload, []byte(`"op":"`+reason+`"`)) {
				t.Fatalf("wire JSON must carry op=%s, got %s", reason, payload)
			}
		})
	}
}
