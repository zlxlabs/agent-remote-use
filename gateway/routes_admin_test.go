package gateway

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// node 令牌只能由 device add 创建；admin token create 拒绝 kind=node（PR#3 收口）。
func TestTokenCreateRejectsNodeKind(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	for _, kind := range []string{proto.KindNode, "agent,node", ""} {
		raw := h.do(t, h.admin, "POST", "/v1/admin/tokens", map[string]string{
			"kind": kind, "user": "u1", "resources": "mac1:echo",
		}, http.StatusBadRequest)
		if code := errCode(t, raw); code != proto.BAD_REQUEST {
			t.Fatalf("token create kind=%q want BAD_REQUEST got %s (%s)", kind, code, raw)
		}
	}
	// device add 生成的节点令牌 kind=node 且绑定设备。
	nodeTok := h.addDevice(t, "mac1")
	id, err := h.g.lookupToken(nodeTok)
	if err != nil {
		t.Fatal(err)
	}
	if id.kind != proto.KindNode || id.device != "mac1" {
		t.Fatalf("device add token kind=%s device=%s want node/mac1", id.kind, id.device)
	}
}

// agent 令牌创建需要 user；admin 令牌不需要资源白名单。
func TestTokenCreateKindRules(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	raw := h.do(t, h.admin, "POST", "/v1/admin/tokens", map[string]string{
		"kind": proto.KindAgent, "user": "u1",
	}, http.StatusOK)
	var out struct {
		ID   string `json:"id"`
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if out.Kind != proto.KindAgent {
		t.Fatalf("kind=%s", out.Kind)
	}
	raw = h.do(t, h.admin, "POST", "/v1/admin/tokens", map[string]string{
		"kind": proto.KindAdmin,
	}, http.StatusOK)
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if out.Kind != proto.KindAdmin {
		t.Fatalf("kind=%s", out.Kind)
	}
}

func TestTokenCreateRejectsEmptyOrLocalAgentUser(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	for _, user := range []string{"", "   ", "\t\n", "local", "LOCAL", " Local "} {
		raw := h.do(t, h.admin, "POST", "/v1/admin/tokens", map[string]string{
			"kind": proto.KindAgent, "user": user, "resources": "mac1:echo",
		}, http.StatusBadRequest)
		if code := errCode(t, raw); code != proto.BAD_REQUEST {
			t.Fatalf("agent token create user=%q want BAD_REQUEST got %s (%s)", user, code, raw)
		}
	}
	// admin 令牌不要求 user（现有行为不变）。
	raw := h.do(t, h.admin, "POST", "/v1/admin/tokens", map[string]string{
		"kind": proto.KindAdmin,
	}, http.StatusOK)
	var out struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.Kind != proto.KindAdmin {
		t.Fatalf("admin create without user=%s err=%v", raw, err)
	}
}
