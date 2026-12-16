package node

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/zlxlabs/agent-remote-use/proto"
)

type reconnectTransport func(*http.Request) (*http.Response, error)

func (f reconnectTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestReconnectFailureBudget(t *testing.T) {
	t.Run("ten minutes and changed error", func(t *testing.T) {
		out := &logCapture{}
		log.SetOutput(out)
		t.Cleanup(func() { log.SetOutput(os.Stderr) })
		synctest.Test(t, func(t *testing.T) {
			n, err := New(Config{GatewayURL: "http://127.0.0.1:1", Token: "test", Device: "test"})
			if err != nil {
				t.Fatal(err)
			}
			attempts := 0
			var times []time.Time
			n.httpClient.Transport = reconnectTransport(func(*http.Request) (*http.Response, error) {
				attempts++
				times = append(times, time.Now())
				if attempts == 3 {
					return nil, errors.New("different failure")
				}
				return nil, errors.New("connection refused")
			})
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- n.Run(ctx) }()
			time.Sleep(10 * time.Minute)
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("Run: %v", err)
			}
			got := out.String()
			if len(times) < 10 {
				t.Fatalf("only %d dials", len(times))
			}
			var gaps []time.Duration
			for i := 1; i < 10; i++ {
				gaps = append(gaps, times[i].Sub(times[i-1]))
			}
			want := []time.Duration{50 * time.Millisecond, 100 * time.Millisecond, 200 * time.Millisecond, 400 * time.Millisecond, 800 * time.Millisecond, 1600 * time.Millisecond, 3200 * time.Millisecond, 5 * time.Second, 5 * time.Second}
			if !reflect.DeepEqual(gaps, want) {
				t.Fatalf("dial gaps = %v, want %v", gaps, want)
			}
			if attempts != 126 || strings.Count(got, "session-ended-with-err") != 12 || len(got) > 4000 {
				t.Fatalf("10 minutes: %d dials, %d log lines, %d bytes", attempts, strings.Count(got, "session-ended-with-err"), len(got))
			}
			if !strings.Contains(got, "different failure") || !strings.Contains(got, "node-reconnect-suppressed=1") {
				t.Fatalf("missing changed error or suppressed count: %q", got)
			}
		})
	})
	t.Run("cancel waiting", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			n, err := New(Config{GatewayURL: "http://127.0.0.1:1", Token: "test", Device: "test"})
			if err != nil {
				t.Fatal(err)
			}
			n.httpClient.Transport = reconnectTransport(func(*http.Request) (*http.Response, error) { return nil, errors.New("refused") })
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- n.Run(ctx) }()
			synctest.Wait()
			before := time.Now()
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("Run: %v", err)
			}
			if time.Now() != before {
				t.Fatal("cancel waited for reconnect timer")
			}
		})
	})
	t.Run("fatal errors", func(t *testing.T) {
		for _, tc := range []struct{ name, code string }{
			{"auth", proto.UNAUTHORIZED}, {"version", proto.VERSION_MISMATCH}, {"pin", proto.GATEWAY_PIN_MISMATCH},
		} {
			t.Run(tc.name, func(t *testing.T) {
				server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if tc.name == "auth" {
						w.WriteHeader(http.StatusUnauthorized)
						_, _ = w.Write([]byte(`{"error":"UNAUTHORIZED"}`))
						return
					}
					c, err := websocket.Accept(w, r, nil)
					if err != nil {
						return
					}
					defer c.CloseNow()
					var hello proto.WSMessage
					if readWS(r.Context(), c, &hello) == nil {
						_ = writeWS(c, proto.WSMessage{Type: "hello_reject", Reason: "version"})
					}
				}))
				cfg := Config{Token: "test", Device: "test"}
				if tc.name == "pin" {
					server.StartTLS()
					cfg.GatewayPin = "sha256:" + strings.Repeat("00", 32)
				} else {
					server.Start()
				}
				defer server.Close()
				cfg.GatewayURL = server.URL
				n, err := New(cfg)
				if err != nil {
					t.Fatal(err)
				}
				attempts := 0
				transport := n.httpClient.Transport
				if transport == nil {
					transport = http.DefaultTransport
				}
				n.httpClient.Transport = reconnectTransport(func(r *http.Request) (*http.Response, error) {
					attempts++
					return transport.RoundTrip(r)
				})
				err = n.Run(t.Context())
				if !proto.Is(err, tc.code) || attempts != 1 {
					t.Fatalf("error=%v dials=%d", err, attempts)
				}
			})
		}
	})
	t.Run("real port recovers and resets", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := ln.Addr().String()
		if err := ln.Close(); err != nil {
			t.Fatal(err)
		}
		connected := make(chan struct{}, 1)
		n, err := New(Config{GatewayURL: "http://" + addr, Token: "test", Device: "test", Connected: connected})
		if err != nil {
			t.Fatal(err)
		}
		dials := make(chan time.Time, 20)
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			dials <- time.Now()
			return (&net.Dialer{}).DialContext(ctx, network, address)
		}
		n.httpClient.Transport = transport
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- n.Run(ctx) }()
		defer func() { cancel(); <-done }()
		for i := 0; i < 5; i++ {
			select {
			case <-dials:
			case <-ctx.Done():
				t.Fatal("missing refused dial")
			}
		}
		ln, err = net.Listen("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		var sessions atomic.Int32
		closed := make(chan time.Time, 1)
		server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer c.CloseNow()
			var hello proto.WSMessage
			if readWS(r.Context(), c, &hello) != nil {
				return
			}
			if writeWS(c, proto.WSMessage{Type: "hello_ok", ProtocolVersion: proto.ProtocolVersion}) != nil {
				return
			}
			if sessions.Add(1) == 1 {
				closed <- time.Now()
				return
			}
			<-r.Context().Done()
		})}
		go func() { _ = server.Serve(ln) }()
		defer server.Close()
		select {
		case <-connected:
		case <-ctx.Done():
			t.Fatal("gateway did not recover")
		}
		var ended time.Time
		select {
		case ended = <-closed:
		case <-ctx.Done():
			t.Fatal("session did not end")
		}
		for {
			select {
			case at := <-dials:
				if at.After(ended) {
					if elapsed := at.Sub(ended); elapsed < 35*time.Millisecond || elapsed > 500*time.Millisecond {
						t.Fatalf("reconnect took %v", elapsed)
					}
					return
				}
			case <-ctx.Done():
				t.Fatal("no dial after disconnect")
			}
		}
	})
}
