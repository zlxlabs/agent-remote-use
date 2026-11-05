package gateway

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// cancel 竞态（P1）回归：已落库 FAILED(CANCELED) 的行不被迟到的真实结果
// 覆盖——finishCall / abandonCall 条件落库（SQL 条件，非先读后写），行不变
// 且响应如实返回 FAILED/CANCELED。确定性构造：直接把行置为已取消再走两个
// 落库入口，不靠时序。改坏 store.go 的 CANCELED 保护条件会红。
func TestCallCancelRowNotOverwrittenByLateResult(t *testing.T) {
	h := startGateway(t)
	agent := h.createAgent(t, "mac1:echo")
	tok, err := h.g.lookupToken(agent)
	if err != nil {
		t.Fatal(err)
	}
	row := callRow{
		TokenID: tok.tokenID, CallID: "c_cancel", DispatchID: "d_cancel", ParamsHash: "h",
		LeaseID: "L1", Device: "mac1", Resource: "echo", Tool: "echo",
		Params: "{}", Status: proto.CallRunning,
	}
	if err := h.g.insertCall(row); err != nil {
		t.Fatal(err)
	}
	if hit, err := h.g.cancelRunningCall(tok.tokenID, "c_cancel"); err != nil || !hit {
		t.Fatalf("cancel running call: hit=%v err=%v", hit, err)
	}

	assertCanceled := func(stage string) {
		t.Helper()
		c, err := h.g.getCall(tok.tokenID, "c_cancel")
		if err != nil {
			t.Fatal(err)
		}
		if c.Status != proto.CallFailed || c.Err.String != "CANCELED" || c.Result.Valid {
			t.Fatalf("%s: canceled row must stay FAILED/CANCELED with no result, got status=%s err=%s result=%v",
				stage, c.Status, c.Err.String, c.Result)
		}
	}
	assertCanceled("after cancelRunningCall")

	// 迟到的真实结果经 finishCall 落库：行不变，响应如实返回已取消。
	resp, err := h.g.finishCall(tok.tokenID, "c_cancel", proto.WSMessage{
		Status: proto.CallSucceeded, Result: json.RawMessage(`{"late":true}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != proto.CallFailed || resp.Error != "CANCELED" {
		t.Fatalf("finishCall on canceled row must report FAILED/CANCELED, got %+v", resp)
	}
	assertCanceled("after finishCall")

	// 放弃等待路径同样不得覆盖已取消的行。
	resp, err = h.g.abandonCall(&wsSession{}, "d_cancel", tok.tokenID, "c_cancel", make(chan proto.WSMessage, 1))
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != proto.CallFailed || resp.Error != "CANCELED" {
		t.Fatalf("abandonCall on canceled row must report FAILED/CANCELED, got %+v", resp)
	}
	assertCanceled("after abandonCall")
}

// 其他状态行为不变：PARTIAL 大结果仍不落库（响应里原样内联，行内只留
// PARTIAL 与原因）。
func TestFinishCallPartialLargeResultStillNotStored(t *testing.T) {
	h := startGateway(t)
	agent := h.createAgent(t, "mac1:echo")
	tok, err := h.g.lookupToken(agent)
	if err != nil {
		t.Fatal(err)
	}
	row := callRow{
		TokenID: tok.tokenID, CallID: "c_partial", DispatchID: "d_partial", ParamsHash: "h",
		LeaseID: "L1", Device: "mac1", Resource: "echo", Tool: "echo",
		Params: "{}", Status: proto.CallRunning,
	}
	if err := h.g.insertCall(row); err != nil {
		t.Fatal(err)
	}
	big := []byte(`{"blob":"` + strings.Repeat("P", proto.ResultFileThreshold+1) + `"}`)
	resp, err := h.g.finishCall(tok.tokenID, "c_partial", proto.WSMessage{
		Status: proto.PARTIAL, Result: json.RawMessage(big), Error: "PARTIAL: stdout_overflow",
	})
	if err != nil {
		t.Fatal(err)
	}
	// 响应原样带给等待中的调用方。
	if resp.Status != proto.PARTIAL || len(resp.Result) != len(big) {
		t.Fatalf("PARTIAL response must carry the full result inline, got status=%s len=%d", resp.Status, len(resp.Result))
	}
	// 行内不落大结果。
	c, err := h.g.getCall(tok.tokenID, "c_partial")
	if err != nil {
		t.Fatal(err)
	}
	if c.Status != proto.PARTIAL || c.Result.Valid {
		t.Fatalf("PARTIAL large result must not be stored, got status=%s result=%v", c.Status, c.Result)
	}
}
