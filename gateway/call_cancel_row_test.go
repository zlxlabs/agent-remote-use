package gateway

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// cancel 竞态：已落库 FAILED(CANCELED) 的行不被迟到的真实结果覆盖，
// 且响应如实返回 FAILED/CANCELED。直接把行置为已取消再走结果上报和
// 放弃等待路径，不靠时序。改坏 store.go 的终态白名单会红。
func TestCallCancelRowNotOverwrittenByLateResult(t *testing.T) {
	t.Parallel()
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
	h.g.mu.Lock()
	watch := h.g.watchCallLocked(row.DispatchID, true)
	h.g.mu.Unlock()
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

	// 迟到的真实结果确认已有终态，不覆盖取消。
	msg := proto.WSMessage{DispatchID: "d_cancel", Status: proto.CallSucceeded, Result: json.RawMessage(`{"late":true}`)}
	if accepted, updated, err := h.g.persistCallResult("mac1", msg); err != nil || !accepted || updated {
		t.Fatalf("late result accepted=%v updated=%v err=%v", accepted, updated, err)
	}
	resp, err := h.g.finishCall(tok.tokenID, "c_cancel", msg)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != proto.CallFailed || resp.Error != "CANCELED" {
		t.Fatalf("finishCall on canceled row must report FAILED/CANCELED, got %+v", resp)
	}
	assertCanceled("after finishCall")

	// 放弃等待路径同样不得覆盖已取消的行。
	resp, err = h.g.abandonCall(row.DispatchID, tok.tokenID, row.CallID, watch, true)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != proto.CallFailed || resp.Error != "CANCELED" {
		t.Fatalf("abandonCall on canceled row must report FAILED/CANCELED, got %+v", resp)
	}
	assertCanceled("after abandonCall")
}

// 首次响应只在等待路径使用原始大 PARTIAL 帧，SQLite 保留终态和原因。
func TestFinishCallPartialLargeResultStillNotStored(t *testing.T) {
	t.Parallel()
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
	msg := proto.WSMessage{
		DispatchID: "d_partial", Status: proto.PARTIAL, Result: json.RawMessage(big), Error: "PARTIAL: stdout_overflow",
	}
	if accepted, updated, err := h.g.persistCallResult("mac1", msg); err != nil || !accepted || !updated {
		t.Fatalf("partial result accepted=%v updated=%v err=%v", accepted, updated, err)
	}
	resp, err := h.g.finishCall(tok.tokenID, "c_partial", msg)
	if err != nil {
		t.Fatal(err)
	}
	const reason = "PARTIAL: result not retained; stdout_overflow"
	if resp.Status != proto.PARTIAL || resp.Error != reason || !bytes.Equal(resp.Result, big) {
		t.Fatalf("PARTIAL response must carry the full result, got status=%s error=%q len=%d", resp.Status, resp.Error, len(resp.Result))
	}
	c, err := h.g.getCall(tok.tokenID, "c_partial")
	if err != nil {
		t.Fatal(err)
	}
	if c.Status != proto.PARTIAL || c.Result.Valid || c.Err.String != reason {
		t.Fatalf("PARTIAL row must only store status and reason, got status=%s result=%d bytes error=%q", c.Status, len(c.Result.String), c.Err.String)
	}
}
