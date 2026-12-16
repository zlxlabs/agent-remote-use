package client

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/internal/tlspin"
)

func TestMCPTransportReuse(t *testing.T) {
	var connections atomic.Int32
	var requests atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = io.WriteString(w, `{"devices":[]}`)
	}))
	srv.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	srv.StartTLS()
	defer srv.Close()
	pin, err := tlspin.PinOf(srv.TLS.Certificates[0])
	if err != nil {
		t.Fatal(err)
	}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := ServeMCP(inR, outW, &Env{Gateway: srv.URL, Token: "test", Pin: pin, Stderr: io.Discard})
		_ = outW.Close()
		done <- err
	}()
	enc, dec := json.NewEncoder(inW), json.NewDecoder(outR)
	if err := enc.Encode(initReq(0)); err != nil {
		t.Fatal(err)
	}
	var initResp map[string]json.RawMessage
	if err := dec.Decode(&initResp); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 50; i++ {
		msg := map[string]any{"jsonrpc": "2.0", "id": i + 1, "method": "tools/call", "params": map[string]any{"name": "device_status", "arguments": map[string]any{}}}
		if err := enc.Encode(msg); err != nil {
			t.Fatal(err)
		}
		var resp struct {
			Result struct {
				IsError bool `json:"isError"`
			} `json:"result"`
			Error json.RawMessage `json:"error"`
		}
		if err := dec.Decode(&resp); err != nil {
			t.Fatal(err)
		}
		if resp.Result.IsError || len(resp.Error) > 0 {
			t.Fatalf("MCP call failed: %+v", resp)
		}
	}
	_ = inW.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	_ = outR.Close()
	if got := requests.Load(); got != 50 {
		t.Fatalf("requests=%d, want 50", got)
	}
	if got := connections.Load(); got > 2 {
		t.Fatalf("connections=%d for 50 sequential requests, want at most 2", got)
	}
	t.Run("redirects", func(t *testing.T) {
		var destination atomic.Int32
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { destination.Add(1) }))
		defer target.Close()
		for _, status := range []int{302, 307, 308} {
			t.Run(fmt.Sprint(status), func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Location", target.URL+"/secret")
					w.WriteHeader(status)
				}))
				defer server.Close()
				err := (&Client{Gateway: server.URL, Token: "test"}).Do("POST", "/", map[string]string{"x": "y"}, nil)
				if err == nil || !strings.Contains(err.Error(), fmt.Sprint(status)) || !strings.Contains(err.Error(), "gateway-unexpected-redirect") || strings.Contains(err.Error(), target.URL) {
					t.Fatalf("redirect error: %v", err)
				}
				if destination.Load() != 0 {
					t.Fatal("redirect delivered request to target")
				}
			})
		}
	})
	t.Run("pin and idle", func(t *testing.T) {
		var requests atomic.Int32
		closed := make(chan struct{}, 4)
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1); _, _ = io.WriteString(w, `{}`) }))
		server.Config.ConnState = func(c net.Conn, state http.ConnState) {
			if state == http.StateClosed {
				closed <- struct{}{}
			}
		}
		server.StartTLS()
		defer server.Close()
		pin, err := tlspin.PinOf(server.TLS.Certificates[0])
		if err != nil {
			t.Fatal(err)
		}
		env := &Env{Gateway: server.URL, Token: "test", Pin: pin, connections: &connectionHolder{}}
		hc, err := env.client().http()
		if err != nil {
			t.Fatal(err)
		}
		hc.Transport.(*http.Transport).IdleConnTimeout = 30 * time.Millisecond
		if err := env.client().Do("GET", "/", nil, nil); err != nil {
			t.Fatal(err)
		}
		select {
		case <-closed:
		case <-time.After(3 * time.Second):
			t.Fatal("idle connection not closed")
		}
		if err := env.client().Do("GET", "/", nil, nil); err != nil {
			t.Fatal(err)
		}
		env.Pin = "sha256:" + strings.Repeat("0", 64)
		if err := env.client().Do("GET", "/", nil, nil); err == nil {
			t.Fatal("wrong pin accepted")
		}
		if requests.Load() != 2 {
			t.Fatalf("wrong pin reached server: %d", requests.Load())
		}
		select {
		case <-closed:
		case <-time.After(3 * time.Second):
			t.Fatal("connection not closed on pin change")
		}
		c := &Client{Gateway: server.URL, Token: "test", Pin: env.Pin, HTTP: server.Client()}
		if _, err := c.StreamWithContext(context.Background(), "GET", "/", nil, -1); err == nil {
			t.Fatal("stream ignored pin")
		}
		if requests.Load() != 2 {
			t.Fatal("stream reached server with wrong pin")
		}
	})
	t.Run("no replay", func(t *testing.T) {
		var posts atomic.Int32
		idle := make(chan net.Conn, 3)
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "POST" {
				posts.Add(1)
				c, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				_ = c.Close()
				return
			}
			_, _ = io.WriteString(w, `{}`)
		}))
		server.Config.ConnState = func(c net.Conn, state http.ConnState) {
			if state == http.StateIdle {
				idle <- c
			}
		}
		server.StartTLS()
		defer server.Close()
		pin, err := tlspin.PinOf(server.TLS.Certificates[0])
		if err != nil {
			t.Fatal(err)
		}
		env := &Env{Gateway: server.URL, Token: "test", Pin: pin, connections: &connectionHolder{}}
		if err := env.client().Do("GET", "/", nil, nil); err != nil {
			t.Fatal(err)
		}
		<-idle
		if err := env.client().Do("POST", "/", map[string]string{"x": "y"}, nil); err == nil {
			t.Fatal("closed response succeeded")
		}
		if posts.Load() != 1 {
			t.Fatalf("posts=%d", posts.Load())
		}
		if err := env.client().Do("GET", "/", nil, nil); err != nil {
			t.Fatal(err)
		}
		conn := <-idle
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
		_ = env.client().Do("POST", "/", map[string]string{"x": "y"}, nil)
		if posts.Load() > 2 {
			t.Fatalf("stale connection replayed: posts=%d", posts.Load())
		}
	})
	t.Run("terminal output remains JSON", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `{"devices":[]}`) }))
		defer server.Close()
		responses := serveMsgs(t, &Env{Gateway: server.URL, Token: "test", StdoutTTY: true, Stderr: io.Discard}, initReq(1), map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": map[string]any{"name": "device_status", "arguments": map[string]any{}}})
		var result mcpToolResult
		if err := json.Unmarshal(responses[1]["result"], &result); err != nil {
			t.Fatal(err)
		}
		if result.IsError || len(result.Content) != 1 || !json.Valid([]byte(result.Content[0].Text)) {
			t.Fatalf("result: %+v", result)
		}
	})
	t.Run("ordinary timeouts and HTTP override", func(t *testing.T) {
		var requests atomic.Int32
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1); _, _ = io.WriteString(w, `{}`) }))
		defer server.Close()
		pin, err := tlspin.PinOf(server.TLS.Certificates[0])
		if err != nil {
			t.Fatal(err)
		}
		env := &Env{Gateway: server.URL, Token: "test", Pin: pin, connections: &connectionHolder{}}
		ordinary, err := env.client().http()
		if err != nil {
			t.Fatal(err)
		}
		if ordinary.Timeout != 60*time.Second {
			t.Fatalf("ordinary timeout %v", ordinary.Timeout)
		}
		special, err := envClient(env, 7*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if special.HTTP.Timeout != 7*time.Second || special.HTTP.Transport != ordinary.Transport {
			t.Fatal("custom timeout or shared transport changed")
		}
		if err := special.Do("GET", "/", nil, nil); err != nil {
			t.Fatal(err)
		}
		c := &Client{Gateway: server.URL, Token: "test", Pin: "sha256:" + strings.Repeat("0", 64), HTTP: server.Client()}
		if err := c.Do("GET", "/", nil, nil); err != nil {
			t.Fatalf("HTTP override ignored: %v", err)
		}
		if requests.Load() != 2 {
			t.Fatalf("requests=%d", requests.Load())
		}
	})

}
