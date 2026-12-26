package gateway

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// call-result-ambiguous-row：同一 User 的两个令牌各建了同名 call_id 时，
// call result 必须用完整调用标识（令牌 + call_id）精确定位调用者自己的行，
// 不能被无关候选行（另一令牌的资源无白名单）拒绝，也不能取错行。
// 改坏 auth.go findCallForIdentity 的候选定位会红。
func TestCallResultLocatesOwnRowAmongSameCallID(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	// 同一 User（createAgent 固定 u1）的两个令牌：A 只授 echo，B 只授 echo2。
	agentA := h.createAgent(t, "mac1:echo")
	agentB := h.createAgent(t, "mac1:echo2")
	tokA, err := h.g.lookupToken(agentA)
	if err != nil {
		t.Fatal(err)
	}
	tokB, err := h.g.lookupToken(agentB)
	if err != nil {
		t.Fatal(err)
	}
	// 两个令牌各建一条 call_id=c_shared 的调用行（去重键是 令牌+call_id），
	// 状态不同便于区分取到的是哪一行。
	rowA := callRow{
		TokenID: tokA.tokenID, CallID: "c_shared", DispatchID: "d_a",
		ParamsHash: "h", LeaseID: "L_a", Device: "mac1", Resource: "echo", Tool: "echo",
		Params: "{}", Status: proto.CallRunning,
	}
	rowB := callRow{
		TokenID: tokB.tokenID, CallID: "c_shared", DispatchID: "d_b",
		ParamsHash: "h", LeaseID: "L_b", Device: "mac1", Resource: "echo2", Tool: "echo",
		Params: "{}", Status: proto.CallSucceeded,
	}
	if err := h.g.insertCall(rowA); err != nil {
		t.Fatal(err)
	}
	if err := h.g.insertCall(rowB); err != nil {
		t.Fatal(err)
	}

	// B 查询自己的 call result：候选里 A 的行（mac1:echo）不在 B 的白名单内，
	// 不得因此被拒绝，且必须取到 B 自己的行（SUCCEEDED，d_b）。
	raw := h.do(t, agentB, "GET", "/v1/calls/c_shared", nil, http.StatusOK)
	var out struct {
		CallID string `json:"call_id"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err, string(raw))
	}
	if out.Status != proto.CallSucceeded {
		t.Fatalf("call result must locate the caller's own row, got status=%s (%s)", out.Status, raw)
	}

	// A 查询同 call_id 取到自己的行（RUNNING）。
	raw = h.do(t, agentA, "GET", "/v1/calls/c_shared", nil, http.StatusOK)
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err, string(raw))
	}
	if out.Status != proto.CallRunning {
		t.Fatalf("call result must locate the caller's own row, got status=%s (%s)", out.Status, raw)
	}

	// 无白名单也无归属的第三令牌仍被拒（行为不变）。
	agentC := h.createAgent(t, "mac1:other")
	h.addDevice(t, "mac1")
	h.do(t, agentC, "GET", "/v1/calls/c_shared", nil, http.StatusUnauthorized)
}

// TestFindCallForIdentityRejectsAmbiguousCrossToken 锁定 B2：
// 多令牌存在同名 call_id 时，admin 与同 user 多可见候选都必须报歧义错，
// 本人令牌仍精确命中，且 lookupTokenByID 异常直接 fail fast。
func TestFindCallForIdentityRejectsAmbiguousCrossToken(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	agentA := h.createAgent(t, "mac1:echo")
	agentB := h.createAgent(t, "mac1:echo2")
	agentBoth := h.createAgent(t, "mac1:echo", "mac1:echo2")
	agentEchoOnly := h.createAgent(t, "mac1:echo")
	tokA, err := h.g.lookupToken(agentA)
	if err != nil {
		t.Fatal(err)
	}
	tokB, err := h.g.lookupToken(agentB)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []callRow{
		{
			TokenID: tokA.tokenID, CallID: "c_ambig", DispatchID: "d_a",
			ParamsHash: "h", LeaseID: "L_a", Device: "mac1", Resource: "echo", Tool: "echo",
			Params: "{}", Status: proto.CallRunning,
		},
		{
			TokenID: tokB.tokenID, CallID: "c_ambig", DispatchID: "d_b",
			ParamsHash: "h", LeaseID: "L_b", Device: "mac1", Resource: "echo2", Tool: "echo",
			Params: "{}", Status: proto.CallSucceeded,
		},
	} {
		if err := h.g.insertCall(row); err != nil {
			t.Fatal(err)
		}
	}

	// 本人令牌精确命中自己的行，不受同名行干扰。
	own := h.do(t, agentA, "GET", "/v1/calls/c_ambig", nil, http.StatusOK)
	var ownOut struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(own, &ownOut); err != nil || ownOut.Status != proto.CallRunning {
		t.Fatalf("own token lookup=%s err=%v, want RUNNING", own, err)
	}

	// 同 user 仅有单资源白名单（仅 1 条可见）：返回唯一可见行。
	single := h.do(t, agentEchoOnly, "GET", "/v1/calls/c_ambig", nil, http.StatusOK)
	if err := json.Unmarshal(single, &ownOut); err != nil || ownOut.Status != proto.CallRunning {
		t.Fatalf("single-visible cross-token lookup=%s err=%v, want RUNNING", single, err)
	}

	// 同 user 持有双资源白名单（2 条可见）与 admin（全可见）均报 BAD_REQUEST 歧义错误，且不取消他人调用。
	for _, tc := range []struct {
		name, token string
	}{
		{"same_user_multi_visible", agentBoth},
		{"admin", h.admin},
	} {
		raw := h.do(t, tc.token, "GET", "/v1/calls/c_ambig", nil, http.StatusBadRequest)
		if code := errCode(t, raw); code != proto.BAD_REQUEST {
			t.Fatalf("%s GET want BAD_REQUEST got %s (%s)", tc.name, code, raw)
		}
		cancelRaw := h.do(t, tc.token, "POST", "/v1/calls/c_ambig/cancel", map[string]string{"lease": "L_a.x"}, http.StatusBadRequest)
		if code := errCode(t, cancelRaw); code != proto.BAD_REQUEST {
			t.Fatalf("%s cancel want BAD_REQUEST got %s (%s)", tc.name, code, cancelRaw)
		}
	}

	// rowA 未被误取消，仍为 RUNNING。
	rowA, err := h.g.getCall(tokA.tokenID, "c_ambig")
	if err != nil || rowA.Status != proto.CallRunning {
		t.Fatalf("rowA status=%v err=%v, must remain RUNNING", rowA, err)
	}

	// lookupTokenByID 失败时 fail fast，不吞错跳过。
	if err := h.g.insertCall(callRow{
		TokenID: "tok_missing", CallID: "c_orphan_tok", DispatchID: "d_orphan",
		ParamsHash: "h", LeaseID: "L_o", Device: "mac1", Resource: "echo", Tool: "echo",
		Params: "{}", Status: proto.CallSucceeded,
	}); err != nil {
		t.Fatal(err)
	}
	orphanRaw := h.do(t, h.admin, "GET", "/v1/calls/c_orphan_tok", nil, http.StatusNotFound)
	if code := errCode(t, orphanRaw); code != proto.NOT_FOUND {
		t.Fatalf("orphan token fail-fast want NOT_FOUND got %s (%s)", code, orphanRaw)
	}
}
