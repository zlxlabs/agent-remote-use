package node

import (
	"bytes"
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

type helloSnapshotInvoker struct {
	stallInv
	calls atomic.Int32
}

func (i *helloSnapshotInvoker) Invoke(tool string, params []byte) ([]byte, error) {
	if i.calls.Add(1) == 2 {
		return i.stallInv.Invoke(tool, params)
	}
	return []byte(`{"n":1}`), nil
}

func TestHelloSnapshotContainsActiveAndUnacknowledgedCalls(t *testing.T) {
	inv := &helloSnapshotInvoker{stallInv: stallInv{enter: make(chan struct{}, 1), rel: make(chan struct{})}}
	defer close(inv.rel)
	ctx, _, connect := resultSessionFixture(t, Config{Adapters: map[string]Invoker{"echo": inv}}, nil)
	disconnect := func(conn *websocket.Conn, done <-chan error) {
		t.Helper()
		if err := conn.CloseNow(); err != nil {
			t.Fatal(err)
		}
		select {
		case <-done:
		case <-ctx.Done():
			t.Fatal("old node session did not exit")
		}
	}
	first, firstDone := connect(`[]`)
	sendResultTestCall(t, first, "d_queued")
	if got := readResultTestFrame(t, ctx, first); got.DispatchID != "d_queued" {
		t.Fatalf("first result dispatch=%q", got.DispatchID)
	}
	sendResultTestCall(t, first, "d_active")
	select {
	case <-inv.enter:
	case <-ctx.Done():
		t.Fatal("active call did not enter its pause point")
	}
	disconnect(first, firstDone)

	second, secondDone := connect(`["d_active","d_queued"]`)
	if got := readResultTestFrame(t, ctx, second); got.DispatchID != "d_queued" || got.ResultExpired {
		t.Fatalf("second session did not replay fresh queued result: %+v", got)
	}
	if err := writeWS(second, proto.WSMessage{Type: proto.WSCallResultAck, DispatchID: "d_queued"}); err != nil {
		t.Fatal(err)
	}
	// 收到 fence 的真实结果证明节点先处理了同一连接上的 ack。
	sendResultTestCall(t, second, "d_fence")
	if got := readResultTestFrame(t, ctx, second); got.DispatchID != "d_fence" {
		t.Fatalf("ack fence returned dispatch=%q", got.DispatchID)
	}
	disconnect(second, secondDone)
	connect(`["d_active","d_fence"]`)
}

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

const resultNotRetained = "PARTIAL: result not retained (INTERNAL)"

func TestNearLimitResultUploadFailureDoesNotBlockOutbox(t *testing.T) {
	for _, tc := range []struct {
		name       string
		payload    string
		wantResult string
		wantError  string
	}{
		{
			// The raw result fits; the envelope and JSON escaping push the frame over.
			name:      "oversized-frame",
			payload:   `"<` + strings.Repeat("x", proto.MaxWSMessage-4) + `"`,
			wantError: resultNotRetained,
		},
		{
			// The raw result does not fit, but json.Marshal compacts the whitespace.
			name:       "compacted-frame",
			payload:    `{"n":1` + strings.Repeat(" ", proto.MaxWSMessage) + `}`,
			wantResult: `{"n":1}`,
			wantError:  resultNotRetained + "; inline attached",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, conn, _ := requireUploadFailureResult(t, "near-limit", tc.payload, tc.wantResult, tc.wantError)
			if err := writeWS(conn, proto.WSMessage{Type: proto.WSCallResultAck, DispatchID: "near-limit"}); err != nil {
				t.Fatal(err)
			}
			sendResultTestCall(t, conn, "small")
			if got := readResultTestFrame(t, ctx, conn); got.DispatchID != "small" || string(got.Result) != `{"n":2}` {
				t.Fatalf("outbox did not send later small result: %+v", got)
			}
		})
	}
}

func TestPartialInlineReservesResultExpiredSpace(t *testing.T) {
	const id = "reserve-expiry"
	candidate := proto.WSMessage{
		Type: "call_result", CallID: id, DispatchID: id, Status: proto.PARTIAL,
		Result: json.RawMessage(`""`), Error: resultNotRetained + "; inline attached",
	}
	empty, err := marshalWSMessage(candidate)
	if err != nil {
		t.Fatal(err)
	}
	payload := `"` + strings.Repeat("x", proto.MaxWSMessage-len(empty)) + `"`
	candidate.Result = json.RawMessage(payload)
	unmarked, err := marshalWSMessage(candidate)
	if err != nil || len(unmarked) != proto.MaxWSMessage {
		t.Fatalf("unmarked candidate: size=%d, err=%v; want exactly %d bytes", len(unmarked), err, proto.MaxWSMessage)
	}
	candidate.ResultExpired = true
	// Use json.Marshal here to measure the frame that the size-checked writer would reject.
	marked, err := json.Marshal(candidate)
	if err != nil || len(marked) <= proto.MaxWSMessage {
		t.Fatalf("marked candidate: size=%d, err=%v; want over %d bytes", len(marked), err, proto.MaxWSMessage)
	}

	requireUploadFailureResult(t, id, payload, "", resultNotRetained)
}

func TestPartialInlineFirstFrameOmitsResultExpired(t *testing.T) {
	payload := `"` + strings.Repeat("x", proto.ResultFileThreshold) + `"`
	_, _, frame := requireUploadFailureResult(t, "fresh-inline", payload, payload, resultNotRetained+"; inline attached")
	if bytes.Contains(frame, []byte(`"result_expired"`)) {
		t.Fatal("first inline PARTIAL frame contains result_expired; want the field omitted")
	}
}

func requireUploadFailureResult(t *testing.T, id, payload, wantResult, wantError string) (context.Context, *websocket.Conn, []byte) {
	t.Helper()
	inv := &nearLimitResultInvoker{payload: []byte(payload)}
	uploaded := make(chan int64, 1)
	ctx, _, connect := resultSessionFixture(t, Config{
		Adapters: map[string]Invoker{"echo": inv},
		DataDir:  t.TempDir(),
		Now:      func() time.Time { return time.Unix(1000, 0) },
	}, func(w http.ResponseWriter, r *http.Request) {
		n, err := io.Copy(io.Discard, r.Body)
		if err == nil {
			uploaded <- n
		}
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(proto.NewError(proto.INTERNAL, "injected upload failure"))
	})
	conn, _ := connect()
	conn.SetReadLimit(2 * proto.MaxWSMessage) // Assert the wire size instead of relying on the peer's limit.
	sendResultTestCall(t, conn, id)
	select {
	case n := <-uploaded:
		if n != int64(len(payload)) {
			t.Fatalf("upload sent %d bytes, want %d", n, len(payload))
		}
	case <-ctx.Done():
		t.Fatal("node did not try to upload the large result")
	}
	typ, frame, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read failure result: %v", err)
	}
	if typ != websocket.MessageText || len(frame) > proto.MaxWSMessage {
		t.Fatalf("want text frame of at most %d bytes, got type=%v size=%d", proto.MaxWSMessage, typ, len(frame))
	}
	var got proto.WSMessage
	if err := json.Unmarshal(frame, &got); err != nil {
		t.Fatalf("decode failure result: %v", err)
	}
	if got.Type != "call_result" || got.CallID != id || got.DispatchID != id || got.Status != proto.PARTIAL ||
		string(got.Result) != wantResult || got.Error != wantError {
		t.Fatalf("want bounded PARTIAL result (result bytes=%d, error=%q), got type=%s call=%s dispatch=%s status=%s result bytes=%d error=%q",
			len(wantResult), wantError, got.Type, got.CallID, got.DispatchID, got.Status, len(got.Result), got.Error)
	}
	return ctx, conn, frame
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
func resultSessionFixture(t *testing.T, cfg Config, upload http.HandlerFunc) (context.Context, *Node, func(...string) (*websocket.Conn, <-chan error)) {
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
	connect := func(wantSnapshot ...string) (*websocket.Conn, <-chan error) {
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
		typ, raw, err := conn.Read(ctx)
		var hello struct {
			Type string          `json:"type"`
			IDs  json.RawMessage `json:"inflight_dispatch_ids"`
		}
		if err != nil || typ != websocket.MessageText {
			t.Fatalf("read hello frame type=%v: %v", typ, err)
		}
		if err := json.Unmarshal(raw, &hello); err != nil || hello.Type != "hello" {
			t.Fatalf("want hello, got type %q: %v", hello.Type, err)
		}
		if len(wantSnapshot) != 0 && string(hello.IDs) != wantSnapshot[0] {
			t.Fatalf("hello inflight_dispatch_ids bytes = %q, want %q", hello.IDs, wantSnapshot[0])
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
		ID: "L1", Device: "test-device", Resources: []string{"echo"}, RemainingMillis: 60_000, Seq: 1,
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
