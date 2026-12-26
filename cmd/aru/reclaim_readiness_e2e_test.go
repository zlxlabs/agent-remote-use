package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/gateway"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/node"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func e2eJSON(t *testing.T, method, url, token string, body any) []byte {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode >= 300 {
		t.Fatalf("%s %s status=%d body=%s", method, url, resp.StatusCode, raw)
	}
	return raw
}

func TestE2EReclaimResultJSONContainsResourceVerdicts(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	admin, err := gateway.Init(dir)
	if err != nil {
		t.Fatal(err)
	}
	g, err := gateway.Open(dir, lease.SystemClock{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close() })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: g.Handler()}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	gwURL := "http://" + ln.Addr().String()
	backendWS := "ws://" + ln.Addr().String() + "/v1/node/ws"

	seen := make(chan []byte, 4)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/node/ws" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		client, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer client.Close(websocket.StatusNormalClosure, "")
		ctx := r.Context()
		backend, _, err := websocket.Dial(ctx, backendWS, &websocket.DialOptions{HTTPHeader: r.Header})
		if err != nil {
			return
		}
		defer backend.Close(websocket.StatusNormalClosure, "")
		client.SetReadLimit(proto.MaxWSMessage)
		backend.SetReadLimit(proto.MaxWSMessage)
		go func() {
			for {
				typ, data, err := backend.Read(ctx)
				if err != nil {
					return
				}
				if client.Write(ctx, typ, data) != nil {
					return
				}
			}
		}()
		for {
			typ, data, err := client.Read(ctx)
			if err != nil {
				return
			}
			if bytes.Contains(data, []byte(`"type":"reclaim_result"`)) {
				select {
				case seen <- append([]byte(nil), data...):
				default:
				}
			}
			if backend.Write(ctx, typ, data) != nil {
				return
			}
		}
	}))
	t.Cleanup(proxy.Close)

	var tokenOut struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(e2eJSON(t, "POST", gwURL+"/v1/admin/tokens", admin, map[string]string{
		"kind": proto.KindAgent, "user": "u1", "resources": "mac1:echo",
	}), &tokenOut); err != nil {
		t.Fatal(err)
	}
	agent := tokenOut.Token
	if err := json.Unmarshal(e2eJSON(t, "POST", gwURL+"/v1/admin/devices", admin, map[string]string{"name": "mac1"}), &tokenOut); err != nil {
		t.Fatal(err)
	}
	connected := make(chan struct{}, 1)
	n, err := node.New(node.Config{
		GatewayURL: proxy.URL, Token: tokenOut.Token, Device: "mac1",
		EnableEcho: true, DataDir: t.TempDir(), Connected: connected,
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
		t.Fatal("node did not connect")
	}

	// #494 客户端前置生成句柄：请求体带 lease_id 与 holder_key_hash，
	// 句柄来自本地生成值（网关响应不含 lease 字段）。
	leaseID, secret, err := proto.NewLeaseHandle()
	if err != nil {
		t.Fatal(err)
	}
	e2eJSON(t, "POST", gwURL+"/v1/leases", agent, map[string]any{
		"device": "mac1", "holder": "aru-test", "resource": "echo",
		"lease_id": leaseID, "holder_key_hash": proto.HashLeaseSecret(secret),
	})
	leaseOut := leaseID + "." + secret
	e2eJSON(t, "POST", gwURL+"/v1/leases/release", agent, map[string]string{"lease_id": leaseOut})

	var raw []byte
	select {
	case raw = <-seen:
	case <-time.After(10 * time.Second):
		t.Fatal("node did not send reclaim_result")
	}
	if !bytes.Contains(raw, []byte(`"resource_verdicts"`)) {
		t.Fatalf("reclaim_result JSON missing resource_verdicts: %s", raw)
	}
	if !bytes.Contains(raw, []byte(`"clean":"proven"`)) {
		t.Fatalf("reclaim_result JSON missing clean=proven: %s", raw)
	}
	if !strings.Contains(string(raw), `"resource":"echo"`) {
		t.Fatalf("reclaim_result JSON missing echo resource: %s", raw)
	}
}
