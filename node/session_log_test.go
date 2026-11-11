package node

import (
	"bytes"
	"context"
	"log"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

type logCapture struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (c *logCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.b.Write(p)
}

func (c *logCapture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.b.String()
}

// TestRunLogsSessionError 锁死会话因拨号失败返回后的日志：必须带字面量
// session-ended-with-err、session ended，以及 session 返回的错误原文。
// 改回不带 err 的 "session ended" 会红。
func TestRunLogsSessionError(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}

	n, err := New(Config{
		GatewayURL: "http://" + addr,
		Token:      "t",
		Device:     "win-session-log",
	})
	if err != nil {
		t.Fatal(err)
	}

	out := &logCapture{}
	log.SetOutput(out)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- n.Run(ctx) }()

	deadline := time.Now().Add(3 * time.Second)
	var got string
	for time.Now().Before(deadline) {
		got = out.String()
		if strings.Contains(got, "session-ended-with-err") &&
			strings.Contains(got, "session ended") &&
			strings.Contains(got, addr) {
			cancel()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("Run did not return after cancel")
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	t.Fatalf("log missing session error (addr=%s); got %q", addr, got)
}
