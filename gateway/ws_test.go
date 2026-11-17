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
		Type: "hello", ProtocolVersion: "3", Device: "mac1", BootID: "boot_test",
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

func TestWSHelloRejectsUnknownOrMismatchedResourceAdapter(t *testing.T) {
	for _, mapping := range []map[string]string{
		{"browser:webbridge:work": "missing"}, {"desktop:agent-desktop": "webbridge"},
	} {
		h := startGateway(t)
		nodeTok := h.addDevice(t, "mac1")
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		header := http.Header{"Authorization": []string{"Bearer " + nodeTok}}
		conn, _, err := websocket.Dial(ctx, "ws://"+h.url[len("http://"):]+"/v1/node/ws", &websocket.DialOptions{HTTPHeader: header})
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		hello, err := json.Marshal(proto.WSMessage{Type: "hello", ProtocolVersion: proto.ProtocolVersion,
			Device: "mac1", BootID: "boot_bad_adapter", ResourceAdapters: mapping})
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
		if err := json.Unmarshal(data, &reply); err != nil || reply.Type != "hello_reject" || reply.Reason == "" {
			t.Fatalf("invalid resource adapter mapping accepted: reply=%+v err=%v", reply, err)
		}
		_ = conn.Close(websocket.StatusNormalClosure, "")
		cancel()
	}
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
	n, err := node.New(node.Config{GatewayURL: h.url, Token: nodeTok, Device: "mac1",
		Adapters: map[string]node.Invoker{"echo": &echo.Adapter{}}, Connected: connected})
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
	h.g.mu.Lock()
	resourceAdapter := h.g.resourceAdapters["mac1"]["echo"]
	h.g.mu.Unlock()
	if resourceAdapter != "echo" {
		t.Fatalf("node hello resource_adapters[echo]=%q, want declaration name echo", resourceAdapter)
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

func TestWSConsumeFailureDoesNotPublishDeviceOnline(t *testing.T) {
	h := startGateway(t)
	agentID, _ := createAgentID(t, h)
	pairingID, secret, _, err := h.g.createPairing(agentID, 600)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.g.redeemPairing(pairingID, secret, "sess", "pair-node", "linux", []string{"echo"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.approvePairing(pairingID, []string{"echo"}); err != nil {
		t.Fatal(err)
	}
	_, _, nodeToken, _, err := h.g.collectPairing(pairingID, "sess")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.db.Exec(`CREATE TRIGGER fail_pairing_consume BEFORE UPDATE OF state ON pairings
		WHEN NEW.state = 'consumed' BEGIN SELECT RAISE(ABORT, 'injected consume failure'); END`); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	header := http.Header{"Authorization": []string{"Bearer " + nodeToken}}
	conn, _, err := websocket.Dial(ctx, "ws://"+h.url[len("http://"):]+"/v1/node/ws", &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		t.Fatal(err)
	}
	hello, err := json.Marshal(proto.WSMessage{
		Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: "pair-node", BootID: "boot_pair",
		ResourceAdapters: map[string]string{"echo": "echo"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageText, hello); err != nil {
		t.Fatal(err)
	}
	if _, _, err := conn.Read(ctx); err == nil || websocket.CloseStatus(err) != websocket.StatusInternalError {
		t.Fatalf("connection close after pairing consume failure: err=%v close=%d", err, websocket.CloseStatus(err))
	}
	_ = conn.Close(websocket.StatusNormalClosure, "")

	var status string
	if err := h.g.db.QueryRow(`SELECT status FROM devices WHERE name = ?`, "pair-node").Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status == proto.DeviceOnline {
		t.Fatalf("device remains online after consume failure: status=%s", status)
	}
}

func TestWSRejectsPairingTokenAfterCollectDeadline(t *testing.T) {
	clock := newStepClock()
	h := startGatewayClock(t, clock)
	agentID, _ := createAgentID(t, h)
	pairingID, secret, _, err := h.g.createPairing(agentID, 600)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.g.redeemPairing(pairingID, secret, "sess", "late-node", "linux", []string{"echo"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.g.approvePairing(pairingID, []string{"echo"}); err != nil {
		t.Fatal(err)
	}
	_, _, nodeToken, _, err := h.g.collectPairing(pairingID, "sess")
	if err != nil || nodeToken == "" {
		t.Fatalf("collect before deadline: token=%q err=%v", nodeToken, err)
	}
	clock.Add(time.Duration(pairingApproveTTL+1) * time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	header := http.Header{"Authorization": []string{"Bearer " + nodeToken}}
	conn, _, err := websocket.Dial(ctx, "ws://"+h.url[len("http://"):]+"/v1/node/ws", &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		t.Fatal(err)
	}
	hello, err := json.Marshal(proto.WSMessage{
		Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: "late-node", BootID: "boot_late",
		ResourceAdapters: map[string]string{"echo": "echo"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx, websocket.MessageText, hello); err != nil {
		t.Fatal(err)
	}
	if _, _, err := conn.Read(ctx); err == nil || websocket.CloseStatus(err) != websocket.StatusInternalError {
		t.Fatalf("late pairing handshake close: err=%v close=%d", err, websocket.CloseStatus(err))
	}
	_ = conn.Close(websocket.StatusNormalClosure, "")

	state, err := h.g.pairingState(pairingID)
	if err != nil || state != pairingExpired {
		t.Fatalf("pairing state=%s err=%v", state, err)
	}
	if _, err := h.g.lookupToken(nodeToken); !proto.Is(err, proto.UNAUTHORIZED) {
		t.Fatalf("expired node token authentication err=%v, want UNAUTHORIZED", err)
	}
	var status string
	if err := h.g.db.QueryRow(`SELECT status FROM devices WHERE name = ?`, "late-node").Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status == proto.DeviceOnline {
		t.Fatalf("device went online after collect deadline: status=%s", status)
	}
}
