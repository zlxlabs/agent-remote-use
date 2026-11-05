package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestDeviceStatusFromNode(t *testing.T) {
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
		Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: "mac1", BootID: "boot_status",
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
	if reply.Type != "hello_ok" {
		t.Fatalf("reply=%+v", reply)
	}
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOnline)
	st, err := json.Marshal(proto.WSMessage{Type: proto.WSDeviceStatus, Status: proto.DeviceLocked, Reason: "screen locked"})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageText, st); err != nil {
		t.Fatal(err)
	}
	waitStatus(t, h, h.admin, "mac1", proto.DeviceLocked)
}
