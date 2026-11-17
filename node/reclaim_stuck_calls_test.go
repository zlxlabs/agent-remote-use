package node

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// reclaim_stuck_calls-wire-payload：实际 writeWS 发出的 WS 字节包含在途调用身份、节点时钟开始秒，且不含调用参数。
func TestReclaimResultWirePayloadIncludesStuckCallIdentity(t *testing.T) {
	h := newNodeHarness(t, t.TempDir())
	h.n.cfg.DrainTimeout = 10 * time.Millisecond
	h.n.cfg.AbortGrace = 10 * time.Millisecond
	h.grant("L_stuck", "echo", 0, 1)
	startedAt := time.Unix(1_700_000_123, 0)
	h.nowMu.Lock()
	h.now = startedAt
	h.nowMu.Unlock()
	h.up.mu.Lock()
	h.up.hold = make(chan struct{})
	h.up.enter = make(chan struct{}, 1)
	h.up.mu.Unlock()
	callDone := make(chan proto.WSMessage, 1)
	go func() {
		callDone <- h.n.handleCall(proto.WSMessage{
			Type: "call", CallID: "c_stuck", DispatchID: "d_stuck", LeaseID: "L_stuck",
			Device: "mac1", Resource: "echo", Tool: "hold",
			Params: json.RawMessage(`{"credential":"must-not-appear"}`),
		})
	}()
	<-h.up.enter
	h.advance(time.Second)

	wire := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		_, payload, err := conn.Read(r.Context())
		if err == nil {
			wire <- payload
		}
	}))
	defer server.Close()
	conn, _, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	reclaimDone := make(chan struct{})
	go func() {
		h.n.runReclaim(proto.WSMessage{
			Type: proto.WSReclaim, LeaseID: "L_stuck", Device: "mac1",
			LeaseResources: []string{"echo"}, Reason: proto.ReclaimRelease, ReclaimID: "rcl_stuck",
		}, func(msg proto.WSMessage) error { return writeWS(conn, msg) })
		close(reclaimDone)
	}()
	var payload []byte
	select {
	case payload = <-wire:
	case <-time.After(5 * time.Second):
		t.Fatal("node did not emit reclaim_result WS bytes")
	}
	<-reclaimDone
	var got proto.WSMessage
	if err := json.Unmarshal(payload, &got); err != nil {
		t.Fatalf("decode actual reclaim_result WS bytes %s: %v", payload, err)
	}
	if got.Status != proto.ReclaimQuarantine || len(got.ReclaimStuckCalls) != 1 {
		t.Fatalf("reclaim result=%+v, want one stuck call and quarantine", got)
	}
	call := got.ReclaimStuckCalls[0]
	if call.DispatchID != "d_stuck" || call.Resource != "echo" || call.Tool != "hold" || call.StartedAt != startedAt.Unix() {
		t.Fatalf("stuck call=%+v, want d_stuck/echo/hold started_at=%d", call, startedAt.Unix())
	}
	for _, field := range []string{`"dispatch_id":"d_stuck"`, `"resource":"echo"`, `"tool":"hold"`, `"started_at":1700000123`} {
		if !strings.Contains(string(payload), field) {
			t.Fatalf("actual WS payload lacks %s: %s", field, payload)
		}
	}
	if strings.Contains(string(payload), "must-not-appear") || strings.Contains(string(payload), `"params"`) {
		t.Fatalf("reclaim_result leaked call parameters: %s", payload)
	}
	h.up.releaseHold()
	<-callDone
}
