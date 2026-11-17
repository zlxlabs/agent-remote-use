package client

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"
)

func statusOp() *Op {
	for i := range table {
		if table[i].Name == "status" {
			return &table[i]
		}
	}
	return nil
}

// statusJSONGolden 用独立的 json.Encoder 重建改动前 printJSON 的输出形状，
// 不复用实现里的 printJSON：实现一旦改变编码行为（缩进、escape、换行），
// 对比即红。
func statusJSONGolden(t *testing.T, decoded map[string]any) string {
	t.Helper()
	var want bytes.Buffer
	enc := json.NewEncoder(&want)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(decoded); err != nil {
		t.Fatal(err)
	}
	return want.String()
}

// TestStatusOutputMatrix 锁死输出分流矩阵：非终端（管道、MCP）一律 JSON
// 且与改动前逐字节一致；终端默认表格；--json 在终端强制 JSON，优先于
// --watch。fixture 来自真网关（startStatusFixtureGateway）。
func TestStatusOutputMatrix(t *testing.T) {
	url, fx := startStatusFixtureGateway(t)
	var decoded map[string]any
	if err := json.Unmarshal(fx.Raw, &decoded); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		tty  bool
		got  map[string]string
		want string
	}{
		{"non-terminal plain", false, nil, "json"},
		{"non-terminal --json", false, map[string]string{"json": "1"}, "json"},
		{"non-terminal --watch (MCP path)", false, map[string]string{"watch": "1"}, "json"},
		{"terminal plain", true, nil, "table"},
		{"terminal --json", true, map[string]string{"json": "1"}, "json"},
		{"terminal --json --watch", true, map[string]string{"json": "1", "watch": "1"}, "json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			flags := tc.got
			if flags == nil {
				flags = map[string]string{}
			}
			var buf bytes.Buffer
			env := &Env{Gateway: url, Token: fx.AdminToken, Stdout: &buf, Stderr: io.Discard, StdoutTTY: tc.tty}
			if err := statusOp().Run(env, flags); err != nil {
				t.Fatal(err)
			}
			out := buf.String()
			if tc.want == "json" {
				if out != statusJSONGolden(t, decoded) {
					t.Fatalf("JSON output diverges from pre-change printJSON bytes:\n got=%q\nwant=%q", out, statusJSONGolden(t, decoded))
				}
				return
			}
			// LEASE 列用真实时钟，剩余时长随渲染时刻浮动，只锁到 holder 为止。
			if !strings.Contains(out, "DEVICE  STATUS            RESOURCE               STATE                                                     HOLDER    LEASE") ||
				!strings.Contains(out, "mac1    online            echo                   held                                                      alice") {
				t.Fatalf("terminal output is not the status table: %q", out)
			}
		})
	}
}

// TestStatusWatchRequiresTerminalExit2 锁 CLI 层拦截：非终端带 --watch
// 报参数错误并退出 2，且不发任何请求（拦截在 Run 之前，gateway 不可达）。
func TestStatusWatchRequiresTerminalExit2(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = w
	code := RunCLI([]string{"status", "--gateway", "http://127.0.0.1:1", "--watch"})
	os.Stderr = old
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := io.Copy(&buf, r); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if code != 2 {
		t.Fatalf("exit=%d want 2", code)
	}
	if msg := buf.String(); !strings.Contains(msg, "--watch requires a terminal stdout") {
		t.Fatalf("stderr=%q want --watch requires a terminal stdout", msg)
	}
}
