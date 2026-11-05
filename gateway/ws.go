package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

type wsSession struct {
	mu           sync.Mutex
	conn         *websocket.Conn
	device       string
	results      map[string]chan proto.WSMessage
	watched      chan string
	writeEntered chan struct{}
	blockWrite   chan struct{}
}

func (s *wsSession) write(msg proto.WSMessage) error {
	if s.blockWrite != nil {
		s.writeEntered <- struct{}{}
		<-s.blockWrite
		return nil
	}
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	if len(b) > proto.MaxWSMessage {
		return proto.NewError(proto.BAD_REQUEST, "websocket message exceeds 16MiB")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conn.Write(context.Background(), websocket.MessageText, b)
}

func (s *wsSession) close(reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.conn.Close(websocket.StatusGoingAway, reason)
}

func (s *wsSession) watch(callID string) chan proto.WSMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.results == nil {
		s.results = make(map[string]chan proto.WSMessage)
	}
	ch := make(chan proto.WSMessage, 1)
	s.results[callID] = ch
	if s.watched != nil {
		s.watched <- callID
	}
	return ch
}

func (s *wsSession) unwatch(callID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.results, callID)
}

func (s *wsSession) deliver(msg proto.WSMessage) {
	s.mu.Lock()
	ch := s.results[msg.DispatchID]
	s.mu.Unlock()
	if ch == nil {
		return
	}
	select {
	case ch <- msg:
	default:
	}
}

func (g *Gateway) handleWS(w http.ResponseWriter, r *http.Request) {
	id, err := g.authenticate(r, []string{proto.KindNode})
	if err != nil {
		writeErr(w, err)
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		proto.Log("-", "-", id.device, "ws accept: "+err.Error())
		return
	}
	conn.SetReadLimit(proto.MaxWSMessage)
	defer conn.Close(websocket.StatusNormalClosure, "")

	typ, data, err := conn.Read(r.Context())
	if err != nil {
		proto.Log("-", "-", id.device, "ws hello read: "+err.Error())
		_ = conn.Close(websocket.StatusMessageTooBig, "message exceeds 16MiB or hello failed")
		return
	}
	if typ != websocket.MessageText {
		_ = conn.Close(websocket.StatusUnsupportedData, "text required")
		return
	}
	var hello proto.WSMessage
	if err := json.Unmarshal(data, &hello); err != nil {
		_ = conn.Close(websocket.StatusPolicyViolation, "invalid json")
		return
	}
	if hello.Type != "hello" {
		_ = conn.Close(websocket.StatusPolicyViolation, "hello required")
		return
	}
	if hello.Device != id.device {
		_ = conn.Close(websocket.StatusPolicyViolation, "device mismatch")
		return
	}
	sess := &wsSession{conn: conn, device: id.device, results: make(map[string]chan proto.WSMessage)}
	if hello.ProtocolVersion != proto.ProtocolVersion {
		_ = g.setDeviceStatus(id.device, proto.DeviceVersionMismatch, hello.ProtocolVersion, hello.BootID)
		reject := proto.WSMessage{
			Type:           "hello_reject",
			Reason:         proto.DeviceVersionMismatch,
			GatewayVersion: proto.ProtocolVersion,
			NodeVersion:    hello.ProtocolVersion,
		}
		_ = sess.write(reject)
		proto.Log("-", "-", id.device, "version_mismatch node="+hello.ProtocolVersion+" gateway="+proto.ProtocolVersion)
		_ = conn.Close(websocket.StatusPolicyViolation, proto.DeviceVersionMismatch)
		return
	}
	if err := g.setDeviceStatus(id.device, proto.DeviceOnline, hello.ProtocolVersion, hello.BootID); err != nil {
		proto.Log("-", "-", id.device, "status: "+err.Error())
		return
	}
	g.mu.Lock()
	old := g.conns[id.device]
	g.conns[id.device] = sess
	leases, _ := g.loadActiveLeases()
	g.mu.Unlock()
	if old != nil && old != sess {
		old.close("replaced")
	}
	if err := sess.write(proto.WSMessage{Type: "hello_ok", ProtocolVersion: proto.ProtocolVersion}); err != nil {
		proto.Log("-", "-", id.device, "hello_ok: "+err.Error())
		g.dropConn(id.device, sess)
		return
	}
	for _, l := range leases {
		if l.Device == id.device {
			g.pushLeaseTo(sess, l, "grant")
		}
	}
	proto.Log("-", "-", id.device, "node online boot_id="+hello.BootID)
	g.readLoop(r.Context(), sess)
	g.dropConn(id.device, sess)
}

func (g *Gateway) readLoop(ctx context.Context, sess *wsSession) {
	for {
		typ, data, err := sess.conn.Read(ctx)
		if err != nil {
			proto.Log("-", "-", sess.device, "ws read: "+err.Error())
			return
		}
		if typ != websocket.MessageText {
			continue
		}
		var msg proto.WSMessage
		if err := json.Unmarshal(data, &msg); err != nil {
			proto.Log("-", "-", sess.device, "ws json: "+err.Error())
			continue
		}
		if msg.Type == "call_result" {
			sess.deliver(msg)
		}
		if msg.Type == proto.WSDeviceStatus {
			if err := g.applyDeviceStatus(sess.device, msg.Status, msg.Reason); err != nil {
				proto.Log("-", "-", sess.device, "device_status: "+err.Error())
			}
		}
	}
}

func (g *Gateway) dropConn(device string, sess *wsSession) {
	g.mu.Lock()
	if g.conns[device] == sess {
		delete(g.conns, device)
		_ = g.markOffline(device)
	}
	g.mu.Unlock()
	proto.Log("-", "-", device, "node offline")
}

func (g *Gateway) pushLeaseTo(sess *wsSession, l *lease.Lease, op string) {
	remaining := l.ExpiresAt.Sub(g.clock.Now().UTC())
	if remaining < 0 {
		remaining = 0
	}
	msg := proto.WSMessage{
		Type: "lease_update",
		Op:   op,
		Lease: &proto.LeaseWire{
			ID:               l.ID,
			Device:           l.Device,
			Resources:        lease.ActiveResources(l),
			Holder:           l.HolderTokenID,
			RemainingSeconds: int64(remaining / time.Second),
		},
	}
	if err := sess.write(msg); err != nil {
		proto.Log("-", l.ID, l.Device, "lease_update: "+err.Error())
	}
}
