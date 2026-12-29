package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestLargePartialHandoffAndAcknowledgment(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		leavesFirst bool
	}{
		{name: "delivery_wins"},
		{name: "departure_wins", leavesFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			admin, err := Init(dir)
			if err != nil {
				t.Fatal(err)
			}
			g, err := openStore(dir, lease.SystemClock{})
			if err != nil {
				t.Fatal(err)
			}
			defer g.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			const device, callID, dispatchID = "mac1", "c_partial_race", "d_partial_race"
			sess := &wsSession{device: device}
			g.mu.Lock()
			waiter := g.watchCallLocked(dispatchID, true)
			found, resume := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			if !tc.leavesFirst {
				g.beforeResultSend = func() {
					close(found)
					<-resume
				}
			}
			g.mu.Unlock()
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
			h := &harness{g: g, url: srv.URL, admin: admin, client: srv.Client()}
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
			if tc.leavesFirst {
				resp, err := g.abandonCall(dispatchID, tok.tokenID, callID, waiter, true)
				if err != nil || resp.Status != proto.CallRunning {
					t.Fatalf("waiter did not leave before delivery: response=%+v error=%v", resp, err)
				}
			}

			peer, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/result-ws", nil)
			if err != nil {
				t.Fatal(err)
			}
			defer peer.CloseNow()
			defer release()
			// 线格式取自 node/file_test.go 的真实节点大结果上传失败分支。
			want := `{"tool":"echo","params":{"blob":"` + strings.Repeat("P", proto.ResultFileThreshold+1) + `"}}`
			const reason = "PARTIAL: result not retained (STORAGE_FULL)"
			frame, err := json.Marshal(proto.WSMessage{
				Type: "call_result", CallID: callID, DispatchID: dispatchID,
				Status: proto.PARTIAL, Result: json.RawMessage(want), Error: reason + "; inline attached",
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := peer.Write(ctx, websocket.MessageText, frame); err != nil {
				t.Fatal(err)
			}
			if !tc.leavesFirst {
				select {
				case <-found:
				case <-ctx.Done():
					t.Fatal("delivery did not reach the pause after finding the waiter")
				}
				// 此刻还没投递。若锁可取得，unwatch 就能抢在发送前摘除等待方。
				if g.mu.TryLock() {
					g.mu.Unlock()
					t.Fatal("waiter can leave between lookup and enqueue")
				}
				leaving := make(chan struct{})
				finished := make(chan error, 1)
				go func() {
					close(leaving)
					resp, err := g.abandonCall(dispatchID, tok.tokenID, callID, waiter, true)
					if err != nil {
						finished <- err
						return
					}
					if resp.Status != proto.PARTIAL || resp.Error != reason || string(resp.Result) != want {
						t.Errorf("waiting response: status=%q error=%q result=%d bytes, want PARTIAL and exact %d-byte result", resp.Status, resp.Error, len(resp.Result), len(want))
					}
					finished <- nil
				}()
				<-leaving
				release()
				select {
				case err := <-finished:
					if err != nil {
						t.Fatal(err)
					}
				case <-ctx.Done():
					t.Fatal("waiting request did not finish")
				}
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
			g.mu.Lock()
			remaining := len(waiter.result.Result)
			_, registered := g.callWaiters[dispatchID]
			g.mu.Unlock()
			if remaining != 0 || registered {
				t.Fatalf("departed waiter still registered=%t or holds %d bytes", registered, remaining)
			}
			select {
			case <-waiter.done:
				if tc.leavesFirst {
					t.Fatal("delivery reached a departed waiter")
				}
			default:
				if !tc.leavesFirst {
					t.Fatal("delivery did not signal the original waiter")
				}
			}
			row, err := g.getCall(tok.tokenID, callID)
			if err != nil {
				t.Fatal(err)
			}
			if row == nil {
				t.Fatal("acknowledged call row is missing")
			}
			if row.Status != proto.PARTIAL || row.Err.String != reason || row.Result.Valid {
				t.Fatalf("acknowledged row: status=%q error=%q result=%d bytes, want PARTIAL, reason and NULL result", row.Status, row.Err.String, len(row.Result.String))
			}
			var queried callResponse
			if err := json.Unmarshal(h.do(t, agent, http.MethodGet, "/v1/calls/"+callID, nil, http.StatusOK), &queried); err != nil {
				t.Fatal(err)
			}
			if queried.CallID != callID || queried.Status != proto.PARTIAL || queried.Error != reason || len(queried.Result) != 0 {
				t.Fatalf("queried call: id=%q status=%q error=%q result=%d bytes, want PARTIAL and only the non-retention reason", queried.CallID, queried.Status, queried.Error, len(queried.Result))
			}
		})
	}
}
