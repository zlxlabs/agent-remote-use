package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/proto"
)

type testLogSink func([]byte)

func (f testLogSink) Write(p []byte) (int, error) {
	f(p)
	return len(p), nil
}

func TestRevokedSessionCannotReceiveCallsBeforeClose(t *testing.T) {
	for _, path := range []string{"/v1/admin/tokens/revoke", "/v1/admin/devices/retoken", "/v1/pair/collect"} {
		t.Run(path, func(t *testing.T) {
			dir := t.TempDir()
			admin, err := Init(dir)
			if err != nil {
				t.Fatal(err)
			}
			g, err := Open(dir, newStepClock())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = g.Close() })
			srv := httptest.NewServer(g.Handler())
			t.Cleanup(srv.Close)
			h := &harness{g: g, admin: admin, url: srv.URL, client: srv.Client()}
			const device = "box"
			agentID, agent := createAgentID(t, h)
			var old string
			var payload map[string]string
			if path == "/v1/pair/collect" {
				id, secret, _, err := g.createPairing(agentID, 600)
				if err != nil {
					t.Fatal(err)
				}
				if err := g.redeemPairing(id, secret, "sess", device, "linux", []string{"echo"}); err != nil {
					t.Fatal(err)
				}
				h.do(t, admin, "POST", "/v1/admin/pairings/approve", map[string]any{"pairing_id": id, "resources": []string{"echo"}}, http.StatusOK)
				payload = map[string]string{"pairing_id": id, "session_key": "sess"}
				h.do(t, "", "POST", path, payload, http.StatusOK)
				// 管理换发的 WebSocket 不消费初次 collect 的配对记录；再次 collect
				// 必须撤销设备的当前令牌，不是配对记录里的上次签发令牌。
				raw := h.do(t, admin, "POST", "/v1/admin/devices/retoken", map[string]string{"name": device}, http.StatusOK)
				var rotated struct{ Token string }
				if err := json.Unmarshal(raw, &rotated); err != nil || rotated.Token == "" {
					t.Fatalf("retoken did not issue a token: %v", err)
				}
				old = rotated.Token
			} else {
				old = h.addDevice(t, device)
				if err := g.grantExactResources(agentID, []resourceGrant{{device, "echo"}}); err != nil {
					t.Fatal(err)
				}
				if path == "/v1/admin/devices/retoken" {
					payload = map[string]string{"name": device}
				} else {
					id, err := g.lookupToken(old)
					if err != nil {
						t.Fatal(err)
					}
					payload = map[string]string{"id": id.tokenID}
				}
			}
			n := dialFakeNode(t, h, device, old, map[string]string{"echo": "echo"})
			leaseHandle := leaseIDFrom(t, acquireBody(t, h, agent, map[string]any{"device": device, "resource": "echo"}, http.StatusOK))
			if frame := n.readFrame(t, "lease grant before revoke"); frame.Type != proto.WSLeaseUpdate {
				t.Fatalf("want lease grant, got %+v", frame)
			}

			beforeClose, callAccepted := make(chan struct{}, 1), make(chan struct{}, 1)
			original := log.Writer()
			log.SetOutput(testLogSink(func(p []byte) {
				switch {
				case bytes.Contains(p, []byte("node_token_revoked_disconnect")):
					beforeClose <- struct{}{}
				case bytes.Contains(p, []byte("call_id=after-revoke ")) && bytes.Contains(p, []byte("call accepted")):
					callAccepted <- struct{}{}
				}
			}))
			t.Cleanup(func() { log.SetOutput(original) })
			g.mu.Lock()
			s := g.conns[device]
			g.mu.Unlock()
			s.mu.Lock() // 阻塞真正的 WS close，而非数据库提交或 g.mu。
			unlock := sync.OnceFunc(s.mu.Unlock)
			defer unlock()

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			type reply struct {
				status int
				body   []byte
				err    error
			}
			post := func(path, token string, body any) <-chan reply {
				t.Helper()
				b, err := json.Marshal(body)
				if err != nil {
					t.Fatal(err)
				}
				req, err := http.NewRequestWithContext(ctx, "POST", srv.URL+path, bytes.NewReader(b))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer "+token)
				done := make(chan reply, 1)
				go func() {
					resp, err := http.DefaultClient.Do(req)
					if err != nil {
						done <- reply{err: err}
						return
					}
					raw, err := ioReadAll(resp)
					done <- reply{resp.StatusCode, raw, err}
				}()
				return done
			}
			changed := post(path, admin, payload)
			select {
			case <-beforeClose:
			case out := <-changed:
				t.Fatalf("no close attempted: %+v", out)
			case <-ctx.Done():
				t.Fatal("did not reach post-commit, pre-close barrier")
			}
			if _, err := g.lookupToken(old); !proto.Is(err, proto.UNAUTHORIZED) {
				t.Fatalf("previous device token wasn't revoked at the close barrier: %v", err)
			}
			called := post("/v1/calls", agent, map[string]any{
				"call_id": "after-revoke", "lease_id": leaseHandle, "resource": "echo", "tool": "echo", "wait": false,
			})
			select {
			case <-callAccepted:
				t.Fatal("call accepted for revoked session before WebSocket close")
			case out := <-called:
				if out.err != nil || out.status != http.StatusServiceUnavailable || errCode(t, out.body) != proto.DEVICE_UNAVAILABLE {
					t.Fatalf("call status=%d body=%s err=%v", out.status, out.body, out.err)
				}
			case <-ctx.Done():
				t.Fatal("call did not return while socket close was held")
			}

			unlock()
			for {
				_, raw, err := n.conn.Read(ctx)
				if websocket.CloseStatus(err) == websocket.StatusGoingAway && strings.Contains(err.Error(), "token revoked") {
					break
				}
				var frame proto.WSMessage
				if err != nil || json.Unmarshal(raw, &frame) != nil || frame.Type == "call" {
					t.Fatalf("old socket did not close cleanly without calls: frame=%s err=%v", raw, err)
				}
			}
			select {
			case out := <-changed:
				if out.err != nil || out.status != http.StatusOK {
					t.Fatalf("token change: status=%d body=%s err=%v", out.status, out.body, out.err)
				}
			case <-ctx.Done():
				t.Fatal("token change did not finish")
			}
		})
	}
}
