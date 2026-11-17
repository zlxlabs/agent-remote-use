package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/adapter/echo"
	"github.com/zlxlabs/agent-remote-use/node"
)

// E2E：经真实网关 HTTP 调用路径（POST /v1/calls）对 echo 资源调未声明
// 动作，响应体错误码保持 BAD_REQUEST，消息含被拒动作名与 device_tools
// 修正提示。改坏 dispatchCall 的 knownAction 拒绝分支会红。
func TestUnknownToolHintOverHTTP(t *testing.T) {
	h := startGateway(t)
	agent := h.createAgent(t, "mac1:echo")
	nodeTok := h.addDevice(t, "mac1")
	connected := make(chan struct{}, 1)
	n, err := node.New(node.Config{
		GatewayURL: h.url,
		Token:      nodeTok,
		Device:     "mac1",
		Adapters:   map[string]node.Invoker{"echo": &echo.Adapter{}},
		Connected:  connected,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = n.Run(ctx) }()
	select {
	case <-connected:
	case <-time.After(3 * time.Second):
		t.Fatal("node did not connect")
	}

	leaseRaw := h.do(t, agent, "POST", "/v1/leases", map[string]string{"holder": "t", "device": "mac1", "resource": "echo"}, http.StatusOK)
	var leaseOut struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(leaseRaw, &leaseOut); err != nil {
		t.Fatal(err)
	}
	denied := h.do(t, agent, "POST", "/v1/calls", map[string]any{
		"call_id": "c_hint", "lease_id": leaseOut.LeaseID, "resource": "echo", "tool": "bogus_action", "params": map[string]any{},
	}, http.StatusBadRequest)
	var out struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(denied, &out); err != nil {
		t.Fatalf("response not JSON: %v: %s", err, denied)
	}
	if out.Error != "BAD_REQUEST" {
		t.Fatalf("error code=%s want BAD_REQUEST: %s", out.Error, denied)
	}
	for _, want := range []string{"bogus_action", "is not declared for resource echo", "device_tools"} {
		if !strings.Contains(out.Message, want) {
			t.Fatalf("hint missing %q: %s", want, out.Message)
		}
	}
}
