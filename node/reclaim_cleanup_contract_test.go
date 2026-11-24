package node

import (
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/adapter/desktop"
	"github.com/zlxlabs/agent-remote-use/adapter/echo"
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
