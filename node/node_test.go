package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// correctness-adapter-events-drop-on-ws-error：资源丢失事件在 WS 写失败时
// 必须保留到重连后按原序发出，且生产者永不阻塞。旧实现把失败事件塞回
// channel 尾部（重连后乱序），生产者在 channel 满时会永久阻塞。
// 改坏 writeAdapterEvents 的保留/重排或 reportWebBridgeLost 的阻塞会红。
func TestAdapterEventsRetainedUntilReconnect(t *testing.T) {
	h := newNodeHarness(t, t.TempDir())
	h.n.reportWebBridgeLost("browser:webbridge:work", "L1")
	h.n.reportWebBridgeLost("browser:webbridge:work", "L2")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	writes := 0
	var delivered []string
	write := func(msg proto.WSMessage) error {
		writes++
		if writes == 1 {
			return errors.New("ws gone")
		}
		delivered = append(delivered, msg.LeaseID)
		if len(delivered) == 2 {
			cancel()
		}
		return nil
	}
	// 断连的会话：首笔事件写失败后 writer 随会话结束。
	h.n.writeAdapterEvents(ctx, write)
	// 重连：新会话的 writer 把保留的事件按原序补发。
	h.n.writeAdapterEvents(ctx, write)
	if len(delivered) != 2 || delivered[0] != "L1" || delivered[1] != "L2" {
		t.Fatalf("events must be retained across a write failure and resent in order, got %v (writes=%d)", delivered, writes)
	}
}

func TestResourceLostReportNeverBlocks(t *testing.T) {
	h := newNodeHarness(t, t.TempDir())
	done := make(chan struct{})
	go func() {
		defer close(done)
		// 超过旧 channel 容量（32）：生产者在断连且无人消费时也不得阻塞。
		for i := 0; i < 40; i++ {
			h.n.reportWebBridgeLost("browser:webbridge:work", fmt.Sprintf("L%d", i))
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("resource-lost report blocked; events must queue without blocking the producer")
	}
}

// 父进程正常退出传入真实 cancel(nil) 后，清理成功只返回 context.Canceled；
// 适配器清理失败必须与取消错误同时保留。
func TestRunCancelAfterParentExit(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(nil)
	if cause := context.Cause(ctx); cause != context.Canceled {
		t.Fatalf("cancel(nil) cause = %v, want context.Canceled", cause)
	}
	newNode := func(adapters map[string]Invoker) *Node {
		n, err := New(Config{GatewayURL: "http://127.0.0.1:1", Token: "t", Device: "d", Adapters: adapters})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if err := newNode(nil).Run(ctx); err != context.Canceled {
		t.Fatalf("clean adapters: err = %v (%T), want exactly context.Canceled", err, err)
	}
	err := newNode(map[string]Invoker{"broken": brokenLifecycle{}}).Run(ctx)
	if err == context.Canceled || !errors.Is(err, context.Canceled) || !errors.Is(err, errBrokenAdapterClose) {
		t.Fatalf("failing adapter close: err = %v, want composite of Canceled and adapter close failure", err)
	}
}

type brokenLifecycle struct{}

var errBrokenAdapterClose = errors.New("adapter close failed")

func (brokenLifecycle) Invoke(string, []byte) ([]byte, error) { return nil, errors.New("unused") }
func (brokenLifecycle) Start() error                          { return nil }
func (brokenLifecycle) Close() error                          { return errBrokenAdapterClose }
