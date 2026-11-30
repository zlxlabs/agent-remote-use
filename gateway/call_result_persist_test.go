package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestLargePartialSurvivesWaiterLeavingBeforeCommit(t *testing.T) {
	dir := t.TempDir()
	admin, err := Init(dir)
	if err != nil {
		t.Fatal(err)
	}
	// 只启动结果帧消费和查询路由，确保没有后台任务借用唯一的数据库连接。
	g, err := openStore(dir, lease.SystemClock{})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	const device, callID, dispatchID = "mac1", "c_partial_race", "d_partial_race"
	sess := &wsSession{device: device}
	waiter := sess.watch(dispatchID)
	mux := http.NewServeMux()
	mux.Handle("/", g.Handler())
	mux.HandleFunc("GET /result-ws", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()
		conn.SetReadLimit(proto.MaxWSMessage)
		sess.conn = conn
		g.readLoop(r.Context(), sess)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	h := &harness{g: g, url: srv.URL, admin: admin}
	agent := h.createAgent(t, "mac1:echo")
	tok, err := g.lookupToken(agent)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.insertCall(callRow{
		TokenID: tok.tokenID, CallID: callID, DispatchID: dispatchID, ParamsHash: "h",
		LeaseID: "L1", Device: device, Resource: "echo", Tool: "echo", Params: "{}", Status: proto.CallRunning,
	}); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	peer, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/result-ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.CloseNow()

	g.db.SetMaxOpenConns(1)
	held, err := g.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	before := g.db.Stats().WaitCount
	// 线格式取自 node/file_test.go 的真实节点大结果上传失败分支。
	want := `{"tool":"echo","params":{"blob":"` + strings.Repeat("P", proto.ResultFileThreshold+1) + `"}}`
	const reason = "PARTIAL: result not retained (" + proto.STORAGE_FULL + "); inline attached"
	frame, err := json.Marshal(proto.WSMessage{
		Type: "call_result", CallID: callID, DispatchID: dispatchID,
		Status: proto.PARTIAL, Result: json.RawMessage(want), Error: reason,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := peer.Write(ctx, websocket.MessageText, frame); err != nil {
		t.Fatal(err)
	}
	// SQL 确实开始等待连接时，旧版已读到有等待方，但 UPDATE 还未执行。
	for g.db.Stats().WaitCount == before {
		select {
		case <-waiter:
			t.Fatal("result reached the waiter before it was persisted")
		case <-ctx.Done():
			t.Fatal("result did not reach the database connection barrier")
		default:
			runtime.Gosched()
		}
	}
	sess.unwatch(dispatchID)
	if err := held.Close(); err != nil {
		t.Fatal(err)
	}

	typ, rawAck, err := peer.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var ack proto.WSMessage
	if err := json.Unmarshal(rawAck, &ack); err != nil {
		t.Fatal(err)
	}
	if typ != websocket.MessageText || ack.Type != "call_result_ack" || ack.DispatchID != dispatchID || len(ack.Result) != 0 || ack.Status != "" {
		t.Fatalf("unexpected acknowledgment frame: %s", rawAck)
	}
	row, err := g.getCall(tok.tokenID, callID)
	if err != nil {
		t.Fatal(err)
	}
	if row == nil {
		t.Fatal("acknowledged call row is missing")
	}
	if row.Status != proto.PARTIAL || row.Err.String != reason || !row.Result.Valid || row.Result.String != want {
		t.Fatalf("acknowledged row: status=%q error=%q result=%d bytes, want PARTIAL and exact %d-byte result", row.Status, row.Err.String, len(row.Result.String), len(want))
	}
	var queried callResponse
	if err := json.Unmarshal(h.do(t, agent, http.MethodGet, "/v1/calls/"+callID, nil, http.StatusOK), &queried); err != nil {
		t.Fatal(err)
	}
	if queried.CallID != callID || queried.Status != proto.PARTIAL || queried.Error != reason || string(queried.Result) != want {
		t.Fatalf("queried call: id=%q status=%q error=%q result=%d bytes, want PARTIAL and exact %d-byte result", queried.CallID, queried.Status, queried.Error, len(queried.Result), len(want))
	}
}
