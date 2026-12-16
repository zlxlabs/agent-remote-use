package client

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// Fragment each frame to expose interleaved writes from concurrent producers.
type mcpFragmentWriter struct {
	out     io.Writer
	entered chan struct{}
	resume  <-chan struct{}
}

func (w mcpFragmentWriter) Write(p []byte) (int, error) {
	for i := range p {
		if _, err := w.out.Write(p[i : i+1]); err != nil {
			return i, err
		}
		if w.entered != nil && i == len(p)/2 && strings.Contains(string(p), `"id":2,`) {
			close(w.entered)
			<-w.resume
		}
		runtime.Gosched()
	}
	return len(p), nil
}

type mcpFailWriter struct {
	writes int
	err    error
}

func (w *mcpFailWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.writes > 1 {
		return 0, w.err
	}
	return len(p), nil
}

func TestMCPOverflowDoesNotBlockInput(t *testing.T) {
	in, input := io.Pipe()
	out, output := io.Pipe()
	done := make(chan error, 1)
	go func() { done <- ServeMCP(in, output, &Env{}) }()
	written := make(chan error, 1)
	go func() {
		enc := json.NewEncoder(input)
		if err := enc.Encode(initReq(1)); err != nil {
			written <- err
			return
		}
		for i := 0; i < 67; i++ {
			if err := enc.Encode(map[string]any{"jsonrpc": "2.0", "id": i + 2, "method": "ping"}); err != nil {
				written <- err
				return
			}
		}
		written <- nil
	}()
	// The first output frame is deliberately never read until cleanup. Input
	// must nevertheless advance past the overflow response.
	select {
	case err := <-written:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Error("overflow response blocked the input reader")
	}
	_ = in.Close()
	_ = input.Close()
	_ = out.Close()
	_ = output.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Error("ServeMCP did not exit after pipes closed")
	}
}

func TestMCPQueueLimitsAndOutput(t *testing.T) {
	type fixture struct {
		writer       *io.PipeWriter
		frames       chan map[string]json.RawMessage
		frameDone    chan error
		done         chan error
		started      chan struct{}
		release      func()
		frameStarted chan struct{}
		resumeFrame  func()
		mu           sync.Mutex
		calls        []string
	}
	setup := func(t *testing.T, pauseFrame bool) *fixture {
		t.Helper()
		f := &fixture{frames: make(chan map[string]json.RawMessage, 256), frameDone: make(chan error, 1), done: make(chan error, 1), started: make(chan struct{})}
		blocked := make(chan struct{})
		var once sync.Once
		f.release = func() { once.Do(func() { close(blocked) }) }
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				CallID string `json:"call_id"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
				return
			}
			f.mu.Lock()
			f.calls = append(f.calls, body.CallID)
			f.mu.Unlock()
			if body.CallID == "c_first" {
				close(f.started)
				<-blocked
			}
			_, _ = fmt.Fprintf(w, `{"call_id":%q,"status":"SUCCEEDED"}`, body.CallID)
		}))
		in, writer := io.Pipe()
		out, outWriter := io.Pipe()
		f.writer = writer
		frameRelease := make(chan struct{})
		var frameOnce sync.Once
		f.resumeFrame = func() { frameOnce.Do(func() { close(frameRelease) }) }
		fragmented := mcpFragmentWriter{out: outWriter}
		if pauseFrame {
			f.frameStarted = make(chan struct{})
			fragmented.entered = f.frameStarted
			fragmented.resume = frameRelease
		}
		go func() {
			err := ServeMCP(in, fragmented, &Env{Gateway: srv.URL, Token: "agent", Stderr: io.Discard})
			_ = outWriter.Close()
			f.done <- err
		}()
		go func() {
			defer close(f.frames)
			scanner := bufio.NewScanner(out)
			for scanner.Scan() {
				var frame map[string]json.RawMessage
				if err := json.Unmarshal(scanner.Bytes(), &frame); err != nil {
					f.frameDone <- err
					return
				}
				f.frames <- frame
			}
			f.frameDone <- scanner.Err()
		}()
		t.Cleanup(func() {
			f.release()
			f.resumeFrame()
			_ = writer.Close()
			_ = in.Close()
			_ = out.Close()
			srv.Close()
		})
		enc := json.NewEncoder(writer)
		if err := enc.Encode(initReq(1)); err != nil {
			t.Fatal(err)
		}
		if err := enc.Encode(mcpToolCall(2, "device_call", mcpCallArgs("c_first", map[string]any{"lease": "L1"}))); err != nil {
			t.Fatal(err)
		}
		select {
		case <-f.started:
		case <-time.After(5 * time.Second):
			t.Fatal("first gateway request did not start")
		}
		return f
	}
	next := func(t *testing.T, f *fixture) map[string]json.RawMessage {
		t.Helper()
		select {
		case frame, ok := <-f.frames:
			if !ok {
				t.Fatalf("output ended before response: %v", <-f.frameDone)
			}
			return frame
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for response")
		}
		return nil
	}
	finish := func(t *testing.T, f *fixture, want int) map[string]map[string]json.RawMessage {
		t.Helper()
		responses := make(map[string]map[string]json.RawMessage)
		for i := 0; i < want; i++ {
			frame := next(t, f)
			id := string(frame["id"])
			if _, exists := responses[id]; exists {
				t.Fatalf("duplicate response id %s", id)
			}
			responses[id] = frame
		}
		select {
		case err := <-f.done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("ServeMCP did not finish")
		}
		if err := <-f.frameDone; err != nil {
			t.Fatalf("invalid output frame: %v", err)
		}
		return responses
	}
	call := func(id int, name string, payload string) map[string]any {
		args := mcpCallArgs(name, map[string]any{"lease": "L1"})
		if payload != "" {
			args["params"] = map[string]any{"message": payload}
		}
		return mcpToolCall(id, "device_call", args)
	}
	t.Run("full queue cancellation and concurrent frames", func(t *testing.T) {
		f := setup(t, true)
		if got := string(next(t, f)["id"]); got != "1" {
			t.Fatalf("initialize id=%s", got)
		}
		proceed := make(chan struct{})
		extraSent := make(chan struct{})
		written := make(chan error, 1)
		go func() {
			enc := json.NewEncoder(f.writer)
			for i := 0; i < 64; i++ {
				if err := enc.Encode(call(10+i, fmt.Sprintf("c_%d", i), "")); err != nil {
					written <- err
					return
				}
			}
			for _, msg := range []any{
				call(1000, "c_rejected", ""),
				map[string]any{"jsonrpc": "2.0", "id": 1001, "method": "ping"},
				map[string]any{"jsonrpc": "2.0", "method": "notifications/cancelled", "params": map[string]any{"requestId": 10}},
				call(1002, "c_barrier", ""),
			} {
				if err := enc.Encode(msg); err != nil {
					written <- err
					return
				}
			}
			<-proceed
			for i := 0; i < 40; i++ {
				if err := enc.Encode(call(2000+i, fmt.Sprintf("c_extra_%d", i), "")); err != nil {
					written <- err
					return
				}
				if i == 0 {
					close(extraSent)
				}
			}
			written <- f.writer.Close()
		}()
		for _, id := range []string{"1000", "1001", "1002"} {
			frame := next(t, f)
			if string(frame["id"]) != id {
				t.Fatalf("response id=%s want %s", frame["id"], id)
			}
			if id == "1001" {
				if !strings.Contains(string(frame["error"]), `"code":-32000`) {
					t.Fatalf("ping response=%s", frame["error"])
				}
			} else if result := string(frame["result"]); !strings.Contains(result, `"isError":true`) || !strings.Contains(result, "mcp-queue-full") || !strings.Contains(result, "not dispatched") || !strings.Contains(result, "safe to initiate again") {
				t.Fatalf("overflow result=%s", result)
			}
		}
		f.release()
		select {
		case <-f.frameStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("first response frame did not start")
		}
		close(proceed)
		select {
		case <-extraSent:
		case <-time.After(5 * time.Second):
			t.Fatal("overflow request was not read during response frame")
		}
		f.resumeFrame()
		if err := <-written; err != nil {
			t.Fatal(err)
		}
		responses := finish(t, f, 1+63+40)
		if _, exists := responses["10"]; exists {
			t.Fatal("cancelled queued request received a response")
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, id := range f.calls {
			if id == "c_0" || id == "c_rejected" || id == "c_barrier" {
				t.Fatalf("unexpected dispatched call %s", id)
			}
		}
		if len(f.calls) < 64 || f.calls[0] != "c_first" {
			t.Fatalf("gateway call count=%d", len(f.calls))
		}
	})
	for _, tc := range []struct {
		name          string
		first, second int
		rejected      int
	}{
		{"combined bytes", 600 << 10, 600 << 10, 21},
		{"single oversized allowed", (1 << 20) + 10, 1, 21},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t, false)
			_ = next(t, f)
			written := make(chan error, 1)
			go func() {
				enc := json.NewEncoder(f.writer)
				if err := enc.Encode(call(20, "c_large", strings.Repeat("x", tc.first))); err != nil {
					written <- err
					return
				}
				if err := enc.Encode(call(tc.rejected, "c_too_large", strings.Repeat("y", tc.second))); err != nil {
					written <- err
					return
				}
				written <- f.writer.Close()
			}()
			frame := next(t, f)
			if string(frame["id"]) != "21" || !strings.Contains(string(frame["result"]), "mcp-queue-full") {
				t.Fatalf("byte overflow response=%v", frame)
			}
			f.release()
			if err := <-written; err != nil {
				t.Fatal(err)
			}
			responses := finish(t, f, 2)
			if _, ok := responses["20"]; !ok {
				t.Fatalf("first large request was rejected: %v", responses)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if strings.Join(f.calls, ",") != "c_first,c_large" {
				t.Fatalf("gateway calls=%v", f.calls)
			}
		})
	}
	t.Run("overflow write error returns", func(t *testing.T) {
		started, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		unblock := func() { once.Do(func() { close(release) }) }
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-release
			_, _ = w.Write([]byte(`{"call_id":"c_first","status":"SUCCEEDED"}`))
		}))
		in, writer := io.Pipe()
		t.Cleanup(func() { unblock(); _ = writer.Close(); _ = in.Close(); srv.Close() })
		want := errors.New("overflow output failed")
		done := make(chan error, 1)
		go func() {
			done <- ServeMCP(in, &mcpFailWriter{err: want}, &Env{Gateway: srv.URL, Token: "agent", Stderr: io.Discard})
		}()
		enc := json.NewEncoder(writer)
		if err := enc.Encode(initReq(1)); err != nil {
			t.Fatal(err)
		}
		if err := enc.Encode(call(2, "c_first", "")); err != nil {
			t.Fatal(err)
		}
		<-started
		go func() {
			for i := 0; i < 65; i++ {
				if enc.Encode(call(10+i, fmt.Sprintf("c_%d", i), "")) != nil {
					return
				}
			}
		}()
		select {
		case err := <-done:
			if !errors.Is(err, want) {
				t.Fatalf("ServeMCP error=%v, want %v", err, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("ServeMCP did not return overflow write error")
		}
	})
}
