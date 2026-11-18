package client

import (
	"testing"
	"time"
)

// CLI Do 保持默认 60 秒 HTTP 客户端超时；MCP 通过 DoContext 的调用级 deadline
// 收紧请求，不改变非 MCP 调用路径。
func TestClientDefaultHTTPTimeoutRemains60Seconds(t *testing.T) {
	c := &Client{Gateway: "http://127.0.0.1", Token: "agent"}
	hc, err := c.http()
	if err != nil {
		t.Fatal(err)
	}
	if hc.Timeout != 60*time.Second {
		t.Fatalf("default HTTP timeout=%s want 60s", hc.Timeout)
	}
}
