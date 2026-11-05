package node

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/proto"
)

type stallInv struct {
	enter, rel chan struct{}
}

func (s *stallInv) Invoke(string, []byte) ([]byte, error) {
	s.enter <- struct{}{}
	<-s.rel
	return []byte(`{"n":1}`), nil
}

type okInv struct{}

func (okInv) Invoke(string, []byte) ([]byte, error) { return []byte(`{"n":2}`), nil }

func TestCallDoesNotBlockReadLoop(t *testing.T) {
	enter, rel := make(chan struct{}, 1), make(chan struct{})
	ready := make(chan *websocket.Conn, 1)
	stop := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/node/ws", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer c.Close(websocket.StatusNormalClosure, "")
		c.SetReadLimit(proto.MaxWSMessage)
		var hello proto.WSMessage
		if err := readWS(r.Context(), c, &hello); err != nil {
			return
		}
		if err := writeWS(c, proto.WSMessage{Type: "hello_ok", ProtocolVersion: proto.ProtocolVersion}); err != nil {
			return
		}
		select {
		case ready <- c:
		case <-r.Context().Done():
			return
		}
		select {
		case <-stop:
		case <-r.Context().Done():
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	connected := make(chan struct{}, 1)
	n, err := New(Config{
		GatewayURL: srv.URL, Token: "t", Device: "mac1", Connected: connected,
		Adapters: map[string]Invoker{"echo": &stallInv{enter: enter, rel: rel}, "echo2": okInv{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = n.Run(ctx) }()
	var conn *websocket.Conn
	select {
	case conn = <-ready:
	case <-time.After(10 * time.Second):
		t.Fatal("ws")
	}
	select {
	case <-connected:
	case <-time.After(10 * time.Second):
		t.Fatal("hello")
	}
	t.Cleanup(func() { close(stop) })
	mustWrite := func(msg proto.WSMessage) {
		t.Helper()
		if err := writeWS(conn, msg); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite(proto.WSMessage{Type: "lease_update", Op: "grant", Lease: &proto.LeaseWire{ID: "L1", Device: "mac1", Resource: "echo"}})
	mustWrite(proto.WSMessage{Type: "call", CallID: "c1", DispatchID: "d1", LeaseID: "L1", Resource: "echo", Tool: "echo", Params: json.RawMessage(`{}`)})
	select {
	case <-enter:
	case <-time.After(10 * time.Second):
		t.Fatal("first invoke")
	}
	mustWrite(proto.WSMessage{Type: "lease_update", Op: "grant", Lease: &proto.LeaseWire{ID: "L2", Device: "mac1", Resource: "echo2"}})
	mustWrite(proto.WSMessage{Type: "call", CallID: "c2", DispatchID: "d2", LeaseID: "L2", Resource: "echo2", Tool: "echo", Params: json.RawMessage(`{}`)})
	readCtx, readCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer readCancel()
	var got proto.WSMessage
	if err := readWS(readCtx, conn, &got); err != nil {
		t.Fatalf("want c2 result, got %v", err)
	}
	if got.CallID != "c2" || got.Status != proto.CallSucceeded {
		t.Fatalf("want c2 SUCCEEDED, got call_id=%s status=%s error=%s", got.CallID, got.Status, got.Error)
	}
	close(rel)
	readCtx2, cancel2 := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel2()
	var first proto.WSMessage
	if err := readWS(readCtx2, conn, &first); err != nil {
		t.Fatal(err)
	}
	if first.CallID != "c1" || first.Status != proto.CallSucceeded {
		t.Fatalf("want c1 SUCCEEDED, got call_id=%s status=%s", first.CallID, first.Status)
	}
}
