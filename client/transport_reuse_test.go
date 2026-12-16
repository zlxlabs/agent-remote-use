package client

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/internal/tlspin"
)

type reuseRoundTrip func(*http.Request) (*http.Response, error)

func (f reuseRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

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
	t.Run("pin, streams and idle close", func(t *testing.T) {
		var accepted, received atomic.Int32
		var active sync.Map
		closed := make(chan struct{}, 2)
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			received.Add(1)
			_, _ = io.WriteString(w, `{}`)
		}))
		server.Config.ConnState = func(conn net.Conn, state http.ConnState) {
			if state == http.StateActive {
				active.Store(conn, true)
			}
			if state == http.StateNew {
				accepted.Add(1)
			}
			if state == http.StateClosed {
				if _, ok := active.LoadAndDelete(conn); !ok {
					return
				}
				select {
				case closed <- struct{}{}:
				default:
				}
			}
		}
		server.StartTLS()
		defer server.Close()
		correct, err := tlspin.PinOf(server.TLS.Certificates[0])
		if err != nil {
			t.Fatal(err)
		}
		env := &Env{Gateway: server.URL, Token: "test", Pin: correct, connections: &connectionHolder{}}
		c := env.client()
		hc, err := c.http()
		if err != nil {
			t.Fatal(err)
		}
		if hc.Timeout != 60*time.Second {
			t.Fatalf("ordinary timeout %v", hc.Timeout)
		}
		transport := hc.Transport.(*http.Transport)
		if transport.IdleConnTimeout <= 0 || transport.MaxIdleConnsPerHost <= 0 {
			t.Fatal("idle pool is unbounded")
		}
		transport.IdleConnTimeout = 30 * time.Millisecond
		if err := c.Do("GET", "/", nil, nil); err != nil {
			t.Fatal(err)
		}
		resp, err := env.client().StreamWithContext(context.Background(), "POST", "/", strings.NewReader("upload"), 6)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if got := accepted.Load(); got != 1 {
			t.Fatalf("ordinary and stream connections = %d", got)
		}
		env.Pin = "sha256:" + strings.Repeat("0", 64)
		if err := env.client().Do("POST", "/", map[string]string{"x": "y"}, nil); err == nil {
			t.Fatal("wrong pin accepted")
		}
		if got := received.Load(); got != 2 {
			t.Fatalf("wrong pin sent request: total %d", got)
		}
		select {
		case <-closed:
		case <-time.After(3 * time.Second):
			t.Fatal("old connection not closed after pin change")
		}
		env.Pin = correct
		hc, err = env.client().http()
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
	})
	t.Run("mutating requests are not resent", func(t *testing.T) {
		var posts atomic.Int32
		idle := make(chan net.Conn, 4)
		closed := make(chan struct{}, 4)
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "POST" {
				posts.Add(1)
				conn, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				_ = conn.Close()
				return
			}
			_, _ = io.WriteString(w, `{}`)
		}))
		server.Config.ConnState = func(conn net.Conn, state http.ConnState) {
			if state == http.StateIdle {
				idle <- conn
			}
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
		if err := env.client().Do("GET", "/", nil, nil); err != nil {
			t.Fatal(err)
		}
		if err := env.client().Do("POST", "/", map[string]string{"x": "y"}, nil); err == nil {
			t.Fatal("closed response succeeded")
		}
		if got := posts.Load(); got != 1 {
			t.Fatalf("POST count = %d", got)
		}
		<-idle // first connection was already closed by the POST handler
		if err := env.client().Do("GET", "/", nil, nil); err != nil {
			t.Fatal(err)
		}
		conn := <-idle
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
		<-closed
		if err := env.client().Do("POST", "/", map[string]string{"x": "y"}, nil); err == nil {
			t.Fatal("closed response succeeded")
		}
		if got := posts.Load(); got > 2 {
			t.Fatalf("stale connection resent POST: total %d", got)
		}
	})

	t.Run("request deadlines", func(t *testing.T) {
		calls := 0
		c := &Client{Gateway: "https://example.test", Token: "test", HTTP: &http.Client{Timeout: 60 * time.Second, Transport: reuseRoundTrip(func(r *http.Request) (*http.Response, error) {
			calls++
			deadline, ok := r.Context().Deadline()
			if !ok {
				t.Error("request has no deadline")
			}
			remaining := time.Until(deadline)
			want := 60 * time.Second
			if calls == 2 {
				want = streamTimeout
			}
			if remaining > want || remaining < want-5*time.Second {
				t.Errorf("deadline remaining %v, want %v", remaining, want)
			}
			if r.GetBody != nil {
				t.Error("POST body can be replayed")
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{}`)), Header: make(http.Header)}, nil
		})}}
		if err := c.Do("POST", "/", map[string]string{"x": "y"}, nil); err != nil {
			t.Fatal(err)
		}
		resp, err := c.Stream("POST", "/", strings.NewReader("upload"), 6)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	})
	t.Run("without pin uses default transport", func(t *testing.T) {
		var connections atomic.Int32
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `{}`) }))
		server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
			if state == http.StateNew {
				connections.Add(1)
			}
		}
		server.Start()
		defer server.Close()
		env := &Env{Gateway: server.URL, Token: "test", connections: &connectionHolder{}}
		hc, err := env.client().http()
		if err != nil {
			t.Fatal(err)
		}
		if hc.Transport != nil {
			t.Fatal("un-pinned transport differs from default")
		}
		for i := 0; i < 2; i++ {
			if err := env.client().Do("GET", "/", nil, nil); err != nil {
				t.Fatal(err)
			}
		}
		if got := connections.Load(); got != 1 {
			t.Fatalf("connections = %d", got)
		}
	})

}
