package gateway

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// call-result-token-usage-of-call：call result / call cancel 的鉴权与查行
// 错误信息补 call_id（鉴权行为不变）。改坏 routes_call.go 的错误包装会红。
func TestCallResultErrorCarriesCallID(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	agentA := h.createAgent(t, "mac1:echo")
	tokA, err := h.g.lookupToken(agentA)
	if err != nil {
		t.Fatal(err)
	}
	row := callRow{
		TokenID: tokA.tokenID, CallID: "c_auth", DispatchID: "d_auth",
		ParamsHash: "h", LeaseID: "L_a", Device: "mac1", Resource: "echo", Tool: "echo",
		Params: "{}", Status: proto.CallRunning,
	}
	if err := h.g.insertCall(row); err != nil {
		t.Fatal(err)
	}
	// 无白名单的令牌查询：仍是 401，但错误信息带 call_id。
	agentC := h.createAgent(t, "mac1:other")
	h.addDevice(t, "mac1")
	raw := h.do(t, agentC, "GET", "/v1/calls/c_auth", nil, http.StatusUnauthorized)
	if !jsonValid(raw) || !strings.Contains(string(raw), "c_auth") {
		t.Fatalf("call result auth error must carry call_id, got %s", raw)
	}
	// cancel 路径同样补 call_id。
	raw = h.do(t, agentC, "POST", "/v1/calls/c_auth/cancel", map[string]any{"lease": "L_a.x"}, http.StatusUnauthorized)
	if !jsonValid(raw) || !strings.Contains(string(raw), "c_auth") {
		t.Fatalf("call cancel auth error must carry call_id, got %s", raw)
	}
	// 查无此调用：NOT_FOUND 信息同样带 call_id。
	raw = h.do(t, agentA, "GET", "/v1/calls/c_missing", nil, http.StatusNotFound)
	if !strings.Contains(string(raw), "c_missing") {
		t.Fatalf("not-found error must carry call_id, got %s", raw)
	}
}

func jsonValid(b []byte) bool {
	var v map[string]any
	return json.Unmarshal(b, &v) == nil
}
