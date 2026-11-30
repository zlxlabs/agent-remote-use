package node

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestCallFinishingAfterReconnectUsesActiveSession(t *testing.T) {
	enter, release := make(chan struct{}, 1), make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	ctx, n, connect := resultSessionFixture(t, Config{
		Adapters: map[string]Invoker{"echo": &stallInv{enter: enter, rel: release}},
	}, nil)
	waitConnected := func() {
		t.Helper()
		select {
		case <-n.cfg.Connected:
		case <-ctx.Done():
			t.Fatal("session did not finish hello_ok")
		}
	}
	old, oldDone := connect()
	waitConnected()
	sendResultTestCall(t, old, "late")
	select {
	case <-enter:
	case <-ctx.Done():
		t.Fatal("call did not reach the upstream pause point")
	}
	if err := old.CloseNow(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-oldDone:
	case <-ctx.Done():
		t.Fatal("old session did not exit while call was paused")
	}

	active, _ := connect()
	waitConnected()
	close(release)
	got := readResultTestFrame(t, ctx, active)
	if got.DispatchID != "late" || string(got.Result) != `{"n":1}` || got.ResultExpired {
		t.Fatalf("new session got result %+v, want fresh late result with n=1", got)
	}
}

func TestResultBatchSurvivesPartialWebSocketWrite(t *testing.T) {
	now := time.Unix(1000, 0)
	ctx, n, connect := resultSessionFixture(t, Config{
		Adapters: map[string]Invoker{"echo": okInv{}},
		Now:      func() time.Time { return now },
	}, nil)
	want := map[string]string{"a": `{"n":11}`, "b": `{"n":12}`, "c": `{"n":13}`}
	for id, result := range want {
		n.cacheResult(proto.WSMessage{
			Type: "call_result", CallID: id, DispatchID: id, Status: proto.CallSucceeded, Result: json.RawMessage(result),
		})
	}
	now = now.Add(4 * time.Minute)
	transport := n.httpClient.Transport
	n.httpClient.Transport = resultFailTransport{http.DefaultTransport}
	broken, brokenDone := connect()
	first := readResultTestFrame(t, ctx, broken)
	if want[first.DispatchID] != string(first.Result) || first.ResultExpired {
		t.Fatalf("first session got result %+v, want one fresh queued result", first)
	}
	// The first write succeeded but was not acknowledged; it must replay too.
	select {
	case err := <-brokenDone:
		if !errors.Is(err, errResultWrite) {
			t.Fatalf("first session ended with %v, want injected result write failure", err)
		}
	case <-ctx.Done():
		t.Fatal("first session did not exit after failed write")
	}

	now = now.Add(2 * time.Minute)
	n.httpClient.Transport = transport
	reconnected, reconnectedDone := connect()
	// The live call follows the whole replay. Checking through that frame also
	// detects duplicate sends during the same session.
	sendResultTestCall(t, reconnected, "fence")
	for {
		got := readResultTestFrame(t, ctx, reconnected)
		if got.DispatchID == "fence" {
			if len(want) != 0 || string(got.Result) != `{"n":2}` || got.ResultExpired {
				t.Fatalf("at live call result %+v, still missing queued results %v or wrong live result", got, want)
			}
			break
		}
		if result, exists := want[got.DispatchID]; !exists || string(got.Result) != result || !got.ResultExpired {
			t.Fatalf("reconnect got unexpected, duplicate or unexpired result %+v, remaining %v", got, want)
		}
		delete(want, got.DispatchID)
		if err := writeWS(reconnected, proto.WSMessage{Type: "call_result_ack", DispatchID: got.DispatchID}); err != nil {
			t.Fatal(err)
		}
	}
	// The result of this call proves the reader applied all preceding ACK frames.
	sendResultTestCall(t, reconnected, "after-acks")
	if got := readResultTestFrame(t, ctx, reconnected); got.DispatchID != "after-acks" {
		t.Fatalf("want post-ACK call result, got %+v", got)
	}
	if err := reconnected.CloseNow(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-reconnectedDone:
	case <-ctx.Done():
		t.Fatal("second session did not exit")
	}
	last, _ := connect()
	// The only outstanding frames are the two live calls we did not ACK.
	sendResultTestCall(t, last, "fresh")
	for _, id := range []string{"fence", "after-acks", "fresh"} {
		if got := readResultTestFrame(t, ctx, last); got.DispatchID != id || string(got.Result) != `{"n":2}` || got.ResultExpired {
			t.Fatalf("want fresh %s and no replay of confirmed batch, got %+v", id, got)
		}
	}
}

func TestNearLimitResultUploadFailureDoesNotBlockOutbox(t *testing.T) {
	// Raw result fits the limit, but the JSON envelope does not.
	payload := []byte(`"` + strings.Repeat("x", proto.MaxWSMessage-3) + `"`)
	inv := &nearLimitResultInvoker{payload: payload}
	uploaded := make(chan int64, 1)
	ctx, _, connect := resultSessionFixture(t, Config{Adapters: map[string]Invoker{"echo": inv}}, func(w http.ResponseWriter, r *http.Request) {
		n, err := io.Copy(io.Discard, r.Body)
		if err == nil {
			uploaded <- n
		}
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(proto.NewError(proto.INTERNAL, "injected upload failure"))
	})
	conn, _ := connect()
	sendResultTestCall(t, conn, "near-limit")
	select {
	case n := <-uploaded:
		if n != int64(len(payload)) {
			t.Fatalf("upload sent %d bytes, want %d", n, len(payload))
		}
	case <-ctx.Done():
		t.Fatal("node did not try to upload the near-limit result")
	}
	var got proto.WSMessage
	if err := readWS(ctx, conn, &got); err != nil {
		t.Fatalf("read failure result: %v", err)
	}
	if got.Type != "call_result" || got.DispatchID != "near-limit" || got.Status != proto.PARTIAL || len(got.Result) != 0 ||
		!strings.Contains(got.Error, "result not retained") {
		t.Fatalf("want bounded PARTIAL result, got type=%s dispatch=%s status=%s bytes=%d error=%q", got.Type, got.DispatchID, got.Status, len(got.Result), got.Error)
	}
	sendResultTestCall(t, conn, "small")
	if got := readResultTestFrame(t, ctx, conn); got.DispatchID != "small" || string(got.Result) != `{"n":2}` {
		t.Fatalf("outbox did not send later small result: %+v", got)
	}
}

type nearLimitResultInvoker struct {
	payload []byte
	first   atomic.Bool
}

func (i *nearLimitResultInvoker) Invoke(string, []byte) ([]byte, error) {
	if i.first.CompareAndSwap(false, true) {
		return i.payload, nil
	}
	return []byte(`{"n":2}`), nil
}

// Keep the HTTP upgrade and wire writes real. The small text frames fit in a
// single coder/websocket buffer flush; only the second result's flush fails.
var errResultWrite = errors.New("injected second call_result write failure")

type resultFailTransport struct{ http.RoundTripper }

func (tr resultFailTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := tr.RoundTripper.RoundTrip(req)
	if err == nil && resp.StatusCode == http.StatusSwitchingProtocols {
		resp.Body = &resultFailSocket{ReadWriteCloser: resp.Body.(io.ReadWriteCloser)}
	}
	return resp, err
}

type resultFailSocket struct {
	io.ReadWriteCloser
	textFrames int
}

func (s *resultFailSocket) Write(p []byte) (int, error) {
	if len(p) > 0 && p[0]&0x0f == byte(websocket.MessageText) {
		s.textFrames++
		if s.textFrames == 3 { // hello, first result, then the failing result
			return 0, errResultWrite
		}
	}
	return s.ReadWriteCloser.Write(p)
}

// resultSessionFixture serves only the gateway side; the real node session
// performs the upgrade, handshake, and publishes results as JSON text frames.
func resultSessionFixture(t *testing.T, cfg Config, upload http.HandlerFunc) (context.Context, *Node, func() (*websocket.Conn, <-chan error)) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	accepted := make(chan *websocket.Conn)
	mux := http.NewServeMux()
	if upload != nil {
		mux.HandleFunc("POST /v1/node/results", upload)
	}
	mux.HandleFunc("GET /v1/node/ws", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		select {
		case accepted <- conn:
		case <-ctx.Done():
			_ = conn.CloseNow()
		}
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	cfg.GatewayURL, cfg.Token, cfg.Device = server.URL, "test-token", "test-device"
	cfg.Connected = make(chan struct{}, 1)
	n, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	connect := func() (*websocket.Conn, <-chan error) {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- n.session(ctx) }()
		var conn *websocket.Conn
		select {
		case conn = <-accepted:
		case err := <-done:
			t.Fatalf("node session ended before upgrade: %v", err)
		case <-ctx.Done():
			t.Fatal("no WebSocket upgrade")
		}
		t.Cleanup(func() { _ = conn.CloseNow() })
		var hello proto.WSMessage
		if err := readWS(ctx, conn, &hello); err != nil || hello.Type != "hello" {
			t.Fatalf("want hello, got type %q: %v", hello.Type, err)
		}
		if err := writeWS(conn, proto.WSMessage{Type: "hello_ok", ProtocolVersion: proto.ProtocolVersion}); err != nil {
			t.Fatal(err)
		}
		return conn, done
	}
	return ctx, n, connect
}

func sendResultTestCall(t *testing.T, conn *websocket.Conn, id string) {
	t.Helper()
	if err := writeWS(conn, proto.WSMessage{Type: proto.WSLeaseUpdate, Op: "grant", Lease: &proto.LeaseWire{
		ID: "L1", Device: "test-device", Resource: "echo",
	}}); err != nil {
		t.Fatal(err)
	}
	if err := writeWS(conn, proto.WSMessage{
		Type: "call", CallID: id, DispatchID: id, LeaseID: "L1", Resource: "echo", Tool: "echo", Params: json.RawMessage(`{}`),
	}); err != nil {
		t.Fatal(err)
	}
}

func readResultTestFrame(t *testing.T, ctx context.Context, conn *websocket.Conn) proto.WSMessage {
	t.Helper()
	var got proto.WSMessage
	if err := readWS(ctx, conn, &got); err != nil {
		t.Fatalf("read call_result: %v", err)
	}
	if got.Type != "call_result" || got.Status != proto.CallSucceeded {
		t.Fatalf("want SUCCEEDED call_result, got %+v", got)
	}
	return got
}
