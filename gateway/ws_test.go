package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/adapter/echo"
	"github.com/zlxlabs/agent-remote-use/node"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestProtocolVersionMismatch(t *testing.T) {
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	header := http.Header{}
	header.Set("Authorization", "Bearer "+nodeTok)
	conn, _, err := websocket.Dial(ctx, "ws://"+h.url[len("http://"):]+"/v1/node/ws", &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	hello, err := json.Marshal(proto.WSMessage{
		Type:            "hello",
		ProtocolVersion: "999",
		Device:          "mac1",
		BootID:          "boot_test",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageText, hello); err != nil {
		t.Fatal(err)
	}
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var reply proto.WSMessage
	if err := json.Unmarshal(data, &reply); err != nil {
		t.Fatal(err)
	}
	if reply.Type != "hello_reject" || reply.Reason != proto.DeviceVersionMismatch {
		t.Fatalf("reply=%+v", reply)
	}
	waitStatus(t, h, h.admin, "mac1", proto.DeviceVersionMismatch)
}

func TestWSMessageTooBig(t *testing.T) {
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	header := http.Header{}
	header.Set("Authorization", "Bearer "+nodeTok)
	conn, _, err := websocket.Dial(ctx, "ws://"+h.url[len("http://"):]+"/v1/node/ws", &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	big := bytes.Repeat([]byte("a"), proto.MaxWSMessage+1)
	if err := conn.Write(ctx, websocket.MessageText, big); err != nil {
		t.Fatalf("write oversized: %v", err)
	}
	_, _, err = conn.Read(ctx)
	if err == nil {
		t.Fatal("expected read error after oversized message")
	}
	if !bytes.Contains([]byte(err.Error()), []byte("too")) && websocket.CloseStatus(err) != websocket.StatusMessageTooBig {
		t.Fatalf("want message too big, got %v (close=%v)", err, websocket.CloseStatus(err))
	}
}

func TestNodeReconnectAfterDisconnect(t *testing.T) {
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	nodeIdentity, err := h.g.lookupToken(nodeTok)
	if err != nil {
		t.Fatal(err)
	}
	if nodeIdentity.kind != proto.KindNode {
		t.Fatalf("node token kind=%s", nodeIdentity.kind)
	}
	var resourceGrants int
	if err := h.g.db.QueryRow(`SELECT COUNT(1) FROM token_resources WHERE token_id = ?`, nodeIdentity.tokenID).Scan(&resourceGrants); err != nil {
		t.Fatal(err)
	}
	if resourceGrants != 0 {
		t.Fatalf("node token has agent resource grants: %d", resourceGrants)
	}
	connected := make(chan struct{}, 8)
	n, err := node.New(node.Config{
		GatewayURL: h.url,
		Token:      nodeTok,
		Device:     "mac1",
		Adapters:   map[string]node.Invoker{"echo": &echo.Adapter{}},
		Connected:  connected,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = n.Run(ctx) }()
	select {
	case <-connected:
	case <-time.After(10 * time.Second):
		t.Fatal("first connect")
	}
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOnline)
	h.g.Disconnect("mac1")
	select {
	case <-connected:
	case <-time.After(10 * time.Second):
		t.Fatal("reconnect did not happen")
	}
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOnline)
}
