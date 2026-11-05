package gateway

import (
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// 节点重连上报的真实结果可以覆盖 LOST（markunknownlost-slow-update-race）：
// 网关在节点重启时先把 RESULT_UNKNOWN 批量定为 LOST，节点 hello 后上报的
// 缓存真实结果（未过缓存寿命）必须能改回真实结果；其他终态不被覆盖。
// 改坏 store.go updateCallByDispatch 的状态白名单会红。
func TestNodeReportOverwritesLostWithRealResult(t *testing.T) {
	h := startGateway(t)
	agent := h.createAgent(t, "mac1:echo")
	tok, err := h.g.lookupToken(agent)
	if err != nil {
		t.Fatal(err)
	}
	insert := func(dispatchID, status string) {
		t.Helper()
		row := callRow{
			TokenID: tok.tokenID, CallID: "c_" + dispatchID, DispatchID: dispatchID,
			ParamsHash: "h", LeaseID: "L1", Device: "mac1", Resource: "echo", Tool: "echo",
			Params: "{}", Status: status,
		}
		if err := h.g.insertCall(row); err != nil {
			t.Fatal(err)
		}
	}
	statusOf := func(dispatchID string) string {
		t.Helper()
		c, err := h.g.getCall(tok.tokenID, "c_"+dispatchID)
		if err != nil {
			t.Fatal(err)
		}
		if c == nil {
			t.Fatalf("call %s missing", dispatchID)
		}
		return c.Status
	}

	// LOST 行：节点重启批量定 LOST 之后，新会话上报的真实 FAILED 改回 FAILED。
	insert("d_lost", proto.LOST)
	h.g.applyCallResult(proto.WSMessage{DispatchID: "d_lost", CallID: "c_d_lost", Status: proto.CallFailed, Error: proto.INTERNAL + ": aborted by close_session"})
	if got := statusOf("d_lost"); got != proto.CallFailed {
		t.Fatalf("fresh node report must overwrite LOST with the real result, got %s", got)
	}

	// 过期缓存上报不改已终态：LOST 保持 LOST（ResultExpired 通道）。
	insert("d_kept", proto.LOST)
	h.g.applyCallResult(proto.WSMessage{DispatchID: "d_kept", CallID: "c_d_kept", Status: proto.CallFailed, ResultExpired: true})
	if got := statusOf("d_kept"); got != proto.LOST {
		t.Fatalf("expired report must keep LOST, got %s", got)
	}

	// 其他终态不被节点上报覆盖：FAILED(CANCELED) 保持。
	insert("d_term", proto.CallFailed)
	h.g.applyCallResult(proto.WSMessage{DispatchID: "d_term", CallID: "c_d_term", Status: proto.CallSucceeded})
	if got := statusOf("d_term"); got != proto.CallFailed {
		t.Fatalf("terminal FAILED must not be overwritten by node report, got %s", got)
	}

	// RESULT_UNKNOWN（网关放弃等待）依旧会被新鲜上报恢复成真实结果。
	insert("d_unk", proto.CallUnknown)
	h.g.applyCallResult(proto.WSMessage{DispatchID: "d_unk", CallID: "c_d_unk", Status: proto.CallSucceeded, Result: []byte(`{"ok":true}`)})
	if got := statusOf("d_unk"); got != proto.CallSucceeded {
		t.Fatalf("RESULT_UNKNOWN must recover from node report, got %s", got)
	}
}
