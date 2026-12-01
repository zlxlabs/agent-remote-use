package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/client"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func runAdminOp(t *testing.T, h *harness, use string, args map[string]string) ([]byte, error) {
	t.Helper()
	var op *client.Op
	for _, candidate := range client.Table() {
		if candidate.Use == use {
			c := candidate
			op = &c
			break
		}
	}
	if op == nil {
		t.Fatalf("client op %q not registered", use)
	}
	var stdout bytes.Buffer
	env := &client.Env{Gateway: h.url, Token: h.admin, Stdout: &stdout, Stderr: io.Discard}
	err := op.Run(env, args)
	return stdout.Bytes(), err
}

func assertNodeWSUnauthorized(t *testing.T, h *harness, token string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	header := http.Header{"Authorization": []string{"Bearer " + token}}
	conn, resp, err := websocket.Dial(ctx, "ws://"+h.url[len("http://"):]+"/v1/node/ws", &websocket.DialOptions{HTTPHeader: header})
	if conn != nil {
		_ = conn.Close(websocket.StatusNormalClosure, "")
	}
	if resp != nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	if err == nil {
		t.Fatal("revoked or superseded node token still completed websocket handshake")
	}
	if resp != nil && resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("node ws status=%d want 401 err=%v", resp.StatusCode, err)
	}
}

func watchConnClose(t *testing.T, conn *websocket.Conn) <-chan error {
	t.Helper()
	closed := make(chan error, 1)
	go func() {
		for {
			_, _, err := conn.Read(context.Background())
			if err != nil {
				closed <- err
				return
			}
		}
	}()
	return closed
}

func waitConnClosed(t *testing.T, closed <-chan error) {
	t.Helper()
	select {
	case err := <-closed:
		if err == nil {
			t.Fatal("websocket close signaled with nil error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("expected websocket close/EOF from gateway")
	}
}

func TestNodeTokenRevokeDisconnectsLiveSession(t *testing.T) {
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	ident, err := h.g.lookupToken(nodeTok)
	if err != nil {
		t.Fatal(err)
	}
	n := dialFakeNode(t, h, "mac1", nodeTok, map[string]string{"echo": "echo"})
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOnline)
	closed := watchConnClose(t, n.conn)
	agent := h.createAgent(t, "mac1:echo")
	leaseRaw := h.do(t, agent, "POST", "/v1/leases", map[string]any{"holder": "t", "device": "mac1", "resource": "echo"}, http.StatusOK)
	var acquired struct {
		ID string `json:"lease"`
	}
	if err := json.Unmarshal(leaseRaw, &acquired); err != nil {
		t.Fatal(err)
	}

	if _, err := runAdminOp(t, h, "admin token revoke", map[string]string{"id": ident.tokenID}); err != nil {
		t.Fatal(err)
	}
	waitConnClosed(t, closed)
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOffline)

	raw := h.do(t, agent, "POST", "/v1/calls", map[string]any{
		"call_id": "after-node-revoke", "lease_id": acquired.ID, "resource": "echo", "tool": "echo", "params": map[string]any{},
	}, http.StatusServiceUnavailable)
	if got := errCode(t, raw); got != proto.DEVICE_UNAVAILABLE {
		t.Fatalf("call after node token revoke error=%s want %s body=%s", got, proto.DEVICE_UNAVAILABLE, raw)
	}
	assertNodeWSUnauthorized(t, h, nodeTok)
}

func TestNodeWSRegisterRejectsRevokeDuringHandshake(t *testing.T) {
	h := startGateway(t)
	nodeTok := h.addDevice(t, "mac1")
	ident, err := h.g.lookupToken(nodeTok)
	if err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{}, 1)
	hold := make(chan struct{})
	testWSRegisterEntered = entered
	testWSRegisterHold = hold
	t.Cleanup(func() {
		testWSRegisterEntered = nil
		testWSRegisterHold = nil
		select {
		case <-hold:
		default:
			close(hold)
		}
	})

	errCh := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		header := http.Header{"Authorization": []string{"Bearer " + nodeTok}}
		conn, _, dialErr := websocket.Dial(ctx, "ws://"+h.url[len("http://"):]+"/v1/node/ws", &websocket.DialOptions{HTTPHeader: header})
		if dialErr != nil {
			errCh <- dialErr
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		hello, marshalErr := json.Marshal(proto.WSMessage{
			Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: "mac1", InflightDispatchIDs: []string{},
			BootID: "boot_race", ResourceAdapters: map[string]string{"echo": "echo"},
		})
		if marshalErr != nil {
			errCh <- marshalErr
			return
		}
		if writeErr := conn.Write(ctx, websocket.MessageText, hello); writeErr != nil {
			errCh <- writeErr
			return
		}
		_, _, readErr := conn.Read(ctx)
		errCh <- readErr
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("connect did not pause after auth before conns register")
	}
	if _, err := runAdminOp(t, h, "admin token revoke", map[string]string{"id": ident.tokenID}); err != nil {
		t.Fatal(err)
	}
	h.g.mu.Lock()
	registered := h.g.conns["mac1"] != nil
	h.g.mu.Unlock()
	if registered {
		t.Fatal("session registered into conns before handshake resumed")
	}
	close(hold)

	select {
	case readErr := <-errCh:
		if readErr == nil {
			t.Fatal("handshake completed after token revoke")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("connect did not finish after revoke")
	}
	h.g.mu.Lock()
	defer h.g.mu.Unlock()
	if h.g.conns["mac1"] != nil {
		t.Fatal("revoked handshake session present in conns")
	}
	if got := h.g.resourceAdapters["mac1"]; len(got) != 0 {
		t.Fatalf("revoked handshake wrote resource adapters %#v", got)
	}
	dev, err := h.g.getDevice("mac1")
	if err != nil {
		t.Fatal(err)
	}
	if dev.BootID != "" {
		t.Fatalf("revoked handshake wrote boot_id=%s", dev.BootID)
	}
}

func TestNodeWSRegisterRejectsRevokedHelloDoesNotMutateOnlineDevice(t *testing.T) {
	h := startGateway(t)
	oldTok := h.addDevice(t, "mac1")
	entered := make(chan struct{}, 1)
	hold := make(chan struct{})
	testWSRegisterEntered = entered
	testWSRegisterHold = hold
	t.Cleanup(func() {
		testWSRegisterEntered = nil
		testWSRegisterHold = nil
		select {
		case <-hold:
		default:
			close(hold)
		}
	})

	errCh := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		header := http.Header{"Authorization": []string{"Bearer " + oldTok}}
		conn, _, dialErr := websocket.Dial(ctx, "ws://"+h.url[len("http://"):]+"/v1/node/ws", &websocket.DialOptions{HTTPHeader: header})
		if dialErr != nil {
			errCh <- dialErr
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		hello, marshalErr := json.Marshal(proto.WSMessage{
			Type: "hello", ProtocolVersion: proto.ProtocolVersion, Device: "mac1", InflightDispatchIDs: []string{},
			BootID: "boot_stale", ResourceAdapters: map[string]string{"echo": "echo"},
		})
		if marshalErr != nil {
			errCh <- marshalErr
			return
		}
		if writeErr := conn.Write(ctx, websocket.MessageText, hello); writeErr != nil {
			errCh <- writeErr
			return
		}
		_, _, readErr := conn.Read(ctx)
		errCh <- readErr
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("stale connect did not pause after auth before device state writes")
	}

	raw, err := runAdminOp(t, h, "admin device retoken", map[string]string{"name": "mac1"})
	if err != nil {
		t.Fatal(err)
	}
	var rotated struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(raw, &rotated); err != nil {
		t.Fatal(err, string(raw))
	}
	if rotated.Token == "" || rotated.Token == oldTok {
		t.Fatalf("retoken did not issue a new node token")
	}

	_ = dialFakeNode(t, h, "mac1", rotated.Token, map[string]string{"echo": "echo", "exec": "exec"})
	waitStatus(t, h, h.admin, "mac1", proto.DeviceOnline)
	agent := h.createAgent(t, "mac1:echo")
	leaseRaw := h.do(t, agent, "POST", "/v1/leases", map[string]any{"holder": "t", "device": "mac1", "resource": "echo"}, http.StatusOK)
	var acquired struct {
		ID string `json:"lease"`
	}
	if err := json.Unmarshal(leaseRaw, &acquired); err != nil {
		t.Fatal(err)
	}
	if acquired.ID == "" {
		t.Fatal("lease acquire returned empty id")
	}

	h.g.mu.Lock()
	liveSess := h.g.conns["mac1"]
	wantAdapters := map[string]string{}
	for k, v := range h.g.resourceAdapters["mac1"] {
		wantAdapters[k] = v
	}
	h.g.mu.Unlock()
	if liveSess == nil {
		t.Fatal("new token node missing from conns before stale hello resumed")
	}
	if wantAdapters["echo"] != "echo" || wantAdapters["exec"] != "exec" {
		t.Fatalf("new token node adapters=%#v", wantAdapters)
	}
	before, err := h.g.getDevice("mac1")
	if err != nil {
		t.Fatal(err)
	}
	if before.Status != proto.DeviceOnline || before.BootID != "boot_inflight" {
		t.Fatalf("new token node before stale resume status=%s boot_id=%s", before.Status, before.BootID)
	}
	held, err := h.g.getLease(leaseRawID(acquired.ID))
	if err != nil {
		t.Fatal(err)
	}
	if held.ReclaimPendingAt != nil {
		t.Fatalf("lease already pending reclaim before stale resume: %v", held.ReclaimPendingAt)
	}

	close(hold)

	select {
	case readErr := <-errCh:
		if readErr == nil {
			t.Fatal("stale handshake completed after token rotate")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stale connect did not finish after rotate")
	}

	waitStatus(t, h, h.admin, "mac1", proto.DeviceOnline)
	after, err := h.g.getDevice("mac1")
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != proto.DeviceOnline {
		t.Fatalf("stale hello changed device status to %s", after.Status)
	}
	if after.BootID != before.BootID {
		t.Fatalf("stale hello changed boot_id %s -> %s", before.BootID, after.BootID)
	}
	h.g.mu.Lock()
	gotSess := h.g.conns["mac1"]
	gotAdapters := h.g.resourceAdapters["mac1"]
	h.g.mu.Unlock()
	if gotSess != liveSess {
		t.Fatal("stale hello replaced the live session in conns")
	}
	if gotAdapters["echo"] != "echo" || gotAdapters["exec"] != "exec" || len(gotAdapters) != len(wantAdapters) {
		t.Fatalf("stale hello overwrote resource adapters %#v want %#v", gotAdapters, wantAdapters)
	}
	stillHeld, err := h.g.getLease(leaseRawID(acquired.ID))
	if err != nil {
		t.Fatal(err)
	}
	if stillHeld.ReclaimPendingAt != nil {
		t.Fatalf("stale hello marked lease pending reclaim: %v", stillHeld.ReclaimPendingAt)
	}
}
