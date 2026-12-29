package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/adapter/echo"
	"github.com/zlxlabs/agent-remote-use/node"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// 回收中止分支的调用终态随 reclaim_result 的专用字段上报
// （reclaim-result-fake-status-lost）：中止的调用真实以 FAILED 结束，
// aru call result 和回收证据都看到 FAILED；不能等单独的 call_result
// 丢失后被 ResultExpired 通道定成 LOST。改坏 reclaim_engine 的上报或
// 应用逻辑会红。
func TestReclaimResultCarriesAbortedCallStatus(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	agent := h.createAgent(t, "mac1:echo")
	tok, err := h.g.lookupToken(agent)
	if err != nil {
		t.Fatal(err)
	}
	row := callRow{
		TokenID: tok.tokenID, CallID: "c_abort", DispatchID: "d_abort",
		ParamsHash: "h", LeaseID: "L1", Device: "mac1", Resource: "echo", Tool: "evaluate",
		Params: "{}", Status: proto.CallUnknown,
	}
	if err := h.g.insertCall(row); err != nil {
		t.Fatal(err)
	}
	// 节点回收中止后发的 reclaim_result（专用字段经 JSON 线格式到达）。
	var msg proto.WSMessage
	if err := json.Unmarshal([]byte(`{"type":"reclaim_result","lease_id":"L1","device":"mac1","op":"expired","status":"ok","resource_verdicts":[{"resource":"echo","clean":"proven","ready":true,"seq":1,"actor_possible":false}],"dispatch_id":"d_abort","aborted_result":{"dispatch_ids":["d_abort"],"status":"FAILED"}}`), &msg); err != nil {
		t.Fatal(err)
	}
	seedReclaimID(t, h, "mac1", "rcl_abort", "echo")
	msg.ReclaimID = "rcl_abort"
	h.g.applyReclaimResult(msg)

	// 穿真实入口：aru call result 看到真实 FAILED。
	raw := h.do(t, agent, "GET", "/v1/calls/c_abort", nil, http.StatusOK)
	if !bytes.Contains(raw, []byte(proto.CallFailed)) {
		t.Fatalf("aru call result must show the real FAILED of the aborted call, got %s", raw)
	}
}

// hello 已把不在集合内的调用定为终态 LOST。此后迟到的 call_result
// 只能收到确认，不能恢复已判定的终态；回收结果也不能覆盖。
func TestNodeReportDoesNotOverwriteTerminalCall(t *testing.T) {
	t.Parallel()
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

	report := func(msg proto.WSMessage, wantUpdated bool) {
		t.Helper()
		if accepted, updated, err := h.g.persistCallResult("mac1", msg); err != nil || !accepted || updated != wantUpdated {
			t.Fatalf("report %s accepted=%v updated=%v err=%v", msg.DispatchID, accepted, updated, err)
		}
	}

	insert("d_lost", proto.CallUnknown)
	if _, err := reconcileCallStatuses(h.g.db, "mac1", []string{}); err != nil {
		t.Fatal(err)
	}
	report(proto.WSMessage{DispatchID: "d_lost", Status: proto.CallSucceeded}, false)
	h.g.mu.Lock()
	changed, err := h.g.updateCallByDispatchLocked("d_lost", proto.CallFailed)
	h.g.mu.Unlock()
	if changed || err != nil {
		t.Fatalf("late aborted result changed=%v err=%v", changed, err)
	}
	if got := statusOf("d_lost"); got != proto.LOST {
		t.Fatalf("reconciled LOST must remain terminal, got %s", got)
	}

	// 过期缓存上报不改已终态：LOST 保持 LOST（ResultExpired 通道）。
	insert("d_kept", proto.CallUnknown)
	report(proto.WSMessage{DispatchID: "d_kept", CallID: "c_d_kept", Status: proto.CallFailed, ResultExpired: true}, true)
	report(proto.WSMessage{DispatchID: "d_kept", CallID: "c_d_kept", Status: proto.CallSucceeded}, false)
	if got := statusOf("d_kept"); got != proto.LOST {
		t.Fatalf("confirmed expired result must keep LOST, got %s", got)
	}

	// 其他终态不被节点上报覆盖：FAILED(CANCELED) 保持。
	insert("d_term", proto.CallFailed)
	report(proto.WSMessage{DispatchID: "d_term", CallID: "c_d_term", Status: proto.CallSucceeded}, false)
	if got := statusOf("d_term"); got != proto.CallFailed {
		t.Fatalf("terminal FAILED must not be overwritten by node report, got %s", got)
	}

	// RESULT_UNKNOWN（网关放弃等待）依旧会被新鲜上报恢复成真实结果。
	insert("d_unk", proto.CallUnknown)
	report(proto.WSMessage{DispatchID: "d_unk", CallID: "c_d_unk", Status: proto.CallSucceeded, Result: []byte(`{"ok":true}`)}, true)
	if got := statusOf("d_unk"); got != proto.CallSucceeded {
		t.Fatalf("RESULT_UNKNOWN must recover from node report, got %s", got)
	}
}

// 串起真实节点与网关：第一次丢结果，第二次提交失败，第三次丢确认，
// 第四次重放同一 dispatch_id。中继只读写原始 WebSocket 帧。
func TestResultReplayAcrossLostFrameAndAck(t *testing.T) {
	t.Parallel()
	h := startGateway(t)
	token := h.addDevice(t, "mac1")
	agent := h.createAgent(t, "mac1:echo")
	const callID = "c_confirm"
	if _, err := h.g.db.Exec(`CREATE TABLE result_commits (dispatch_id TEXT);
		CREATE TRIGGER count_result_commits AFTER UPDATE OF status ON calls
		WHEN NEW.call_id = 'c_confirm' AND NEW.status = 'SUCCEEDED'
		BEGIN INSERT INTO result_commits VALUES (NEW.dispatch_id); END;
		CREATE TRIGGER fail_result_commit BEFORE UPDATE OF status ON calls
		WHEN NEW.call_id = 'c_confirm' AND NEW.status = 'SUCCEEDED'
		BEGIN SELECT RAISE(ABORT, 'injected result commit failure'); END;`); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	type event struct {
		session int32
		frame   proto.WSMessage
	}
	events := make(chan event, 6)
	persist := make(chan struct{})
	var sessions atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer peer.CloseNow()
		upstream, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(h.url, "http")+r.URL.Path,
			&websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {r.Header.Get("Authorization")}}})
		if err != nil {
			return
		}
		defer upstream.CloseNow()
		peer.SetReadLimit(proto.MaxWSMessage)
		upstream.SetReadLimit(proto.MaxWSMessage)
		attempt := sessions.Add(1)
		pump := func(from, to *websocket.Conn, kind string, drop int32) {
			defer from.CloseNow()
			defer to.CloseNow()
			for {
				typ, raw, err := from.Read(ctx)
				if err != nil {
					return
				}
				var frame proto.WSMessage
				if err := json.Unmarshal(raw, &frame); err != nil {
					return
				}
				if frame.Type == kind {
					select {
					case events <- event{attempt, frame}:
					case <-ctx.Done():
						return
					}
					if attempt == drop {
						return
					}
					if kind == "call_result" && attempt == 3 {
						select {
						case <-persist:
						case <-ctx.Done():
							return
						}
					}
				}
				if err := to.Write(ctx, typ, raw); err != nil {
					return
				}
			}
		}
		downDone := make(chan struct{})
		go func() {
			defer close(downDone)
			pump(upstream, peer, "call_result_ack", 3)
		}()
		pump(peer, upstream, "call_result", 1)
		<-downDone
	}))
	t.Cleanup(proxy.Close)
	invoker := &echo.Adapter{}
	connected := make(chan struct{}, 1)
	n, err := node.New(node.Config{GatewayURL: proxy.URL, Token: token, Device: "mac1", Connected: connected,
		Adapters: map[string]node.Invoker{"echo": invoker}})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- n.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	select {
	case <-connected:
	case <-ctx.Done():
		t.Fatal("node did not connect through relay")
	}
	leaseID := acquireEcho(t, h, agent)
	body := callBody(callID, leaseID, "echo", "echo", json.RawMessage(`{"n":9}`))
	body["wait"] = false
	h.do(t, agent, "POST", "/v1/calls", body, http.StatusOK)

	read := func(session int32, kind string) proto.WSMessage {
		t.Helper()
		select {
		case got := <-events:
			if got.session != session || got.frame.Type != kind || got.frame.DispatchID == "" {
				t.Fatalf("want %s on session %d, got %+v", kind, session, got)
			}
			return got.frame
		case <-ctx.Done():
			t.Fatalf("missing %s on session %d", kind, session)
			return proto.WSMessage{}
		}
	}
	first := read(1, "call_result")
	const result = `{"tool":"echo","params":{"n":9}}`
	if first.CallID != callID || first.Status != proto.CallSucceeded || string(first.Result) != result {
		t.Fatalf("unexpected original result: %+v", first)
	}
	assertResult := func(wantStatus, wantResult string, wantCommits int) {
		t.Helper()
		raw := h.do(t, agent, "GET", "/v1/calls/"+callID, nil, http.StatusOK)
		var got callResponse
		if err := json.Unmarshal(raw, &got); err != nil || got.Status != wantStatus || string(got.Result) != wantResult {
			t.Fatalf("want %s result %q, got %s (%v)", wantStatus, wantResult, raw, err)
		}
		var commits int
		if err := h.g.db.QueryRow(`SELECT COUNT(*) FROM result_commits WHERE dispatch_id = ?`, first.DispatchID).Scan(&commits); err != nil || commits != wantCommits {
			t.Fatalf("want %d terminal writes, got %d (%v)", wantCommits, commits, err)
		}
	}
	for _, attempt := range []int32{2, 3, 4} {
		replayed := read(attempt, "call_result")
		if replayed.DispatchID != first.DispatchID || replayed.CallID != callID || replayed.Status != first.Status || string(replayed.Result) != result || replayed.ResultExpired {
			t.Fatalf("replay changed the dispatch or result: %+v", replayed)
		}
		if attempt == 2 {
			continue // commit failure must close the connection without an ACK
		}
		if attempt == 3 {
			assertResult(proto.CallRunning, "", 0)
			if _, err := h.g.db.Exec(`DROP TRIGGER fail_result_commit`); err != nil {
				t.Fatal(err)
			}
			close(persist)
		}
		ack := read(attempt, "call_result_ack")
		if ack.DispatchID != first.DispatchID || len(ack.Result) != 0 || ack.Status != "" {
			t.Fatalf("unexpected result acknowledgment: %+v", ack)
		}
		assertResult(proto.CallSucceeded, result, 1)
	}
	if got := invoker.Invokes.Load(); got != 1 {
		t.Fatalf("tool was invoked %d times, want once", got)
	}
}
