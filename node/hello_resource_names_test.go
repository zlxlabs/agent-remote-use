package node

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/proto"
)

type namedDecl struct {
	name, resource string
}

func (n namedDecl) Invoke(string, []byte) ([]byte, error) { return nil, nil }

func (n namedDecl) Decl() proto.AdapterDecl {
	return proto.AdapterDecl{Name: n.name, Resource: n.resource}
}

// TestHelloResourceAdapterBytesUseBackendNames 锁死节点 hello 实际写出的
// WebSocket JSON 字节：资源名带后端，旧名 browser:<profile> / desktop 不出现。
func TestHelloResourceAdapterBytesUseBackendNames(t *testing.T) {
	got := make(chan []byte, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/node/ws", func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer c.Close(websocket.StatusNormalClosure, "")
		c.SetReadLimit(proto.MaxWSMessage)
		_, data, err := c.Read(r.Context())
		if err != nil {
			return
		}
		select {
		case got <- append([]byte(nil), data...):
		default:
		}
		var hello proto.WSMessage
		if err := json.Unmarshal(data, &hello); err != nil {
			return
		}
		_ = writeWS(c, proto.WSMessage{Type: "hello_ok", ProtocolVersion: proto.ProtocolVersion})
		<-r.Context().Done()
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	n, err := New(Config{
		GatewayURL: srv.URL, Token: "t", Device: "mac1",
		Adapters: map[string]Invoker{
			"desktop:agent-desktop":  namedDecl{name: "desktop", resource: "desktop:agent-desktop"},
			"browser:webbridge:work": namedDecl{name: "webbridge", resource: "browser:webbridge:*"},
			"browser:ego:work":       namedDecl{name: "ego", resource: "browser:ego:*"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = n.Run(ctx) }()

	var raw []byte
	select {
	case raw = <-got:
	case <-time.After(10 * time.Second):
		t.Fatal("node did not write hello")
	}
	for _, want := range []string{
		`"desktop:agent-desktop":"desktop"`,
		`"browser:webbridge:work":"webbridge"`,
		`"browser:ego:work":"ego"`,
	} {
		if !bytes.Contains(raw, []byte(want)) {
			t.Fatalf("hello bytes missing %s: %s", want, raw)
		}
	}
	if bytes.Contains(raw, []byte(`"browser:work"`)) {
		t.Fatalf("hello bytes still contain old browser name: %s", raw)
	}
	if bytes.Contains(raw, []byte(`"desktop":`)) {
		t.Fatalf("hello bytes still contain old desktop key: %s", raw)
	}
}
