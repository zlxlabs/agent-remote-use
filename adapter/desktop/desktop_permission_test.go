package desktop

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestHealthSurfaceReadFailureClassification(t *testing.T) {
	fixture, err := os.ReadFile("testdata/surface_read_retry_safe.json")
	if err != nil {
		t.Fatal(err)
	}
	// 保留录制的嵌套错误形状，只替换 AX 错误值，让 safe retry 分支单独生效。
	otherAX := bytes.Replace(fixture, []byte(`"ax_error":-25211`), []byte(`"ax_error":-25204`), 1)
	cases := []struct {
		name, mode, output, wantCode, wantMsg string
		transient                             bool
	}{
		{"ax_error -25211", "surface-read-ax-mismatch", string(fixture), proto.PERMISSION_MISSING, "authorization does not match the current program", true},
		{"other surface read with safe retry", "surface-read-retry-safe", string(otherAX), proto.TOOL_UNAVAILABLE, "temporary accessibility surface read failure", false},
		{"surface read without safe retry", "surface-read-no-retry", `{"error":{"code":"PERM_DENIED","details":{"kind":"surface_read"}}}`, proto.PERMISSION_MISSING, "PERM_DENIED", false},
		{"ordinary permission denial", "perm", `{"command":"list-windows","error":{"code":"PERM_DENIED"},"ok":false,"version":"2.5"}` + "\n", proto.PERMISSION_MISSING, "PERM_DENIED", false},
	}
	bin := buildFake(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ARU_FAKE_MODE", tc.mode)
			t.Setenv("ARU_ARGV_FILE", filepath.Join(t.TempDir(), "argv.bin"))

			calls := 0
			a := New(Config{Bin: bin})
			a.execer = func(bin string, argv []string) ([]byte, error) {
				calls++
				if !slices.Equal(argv, []string{"list-windows"}) {
					t.Fatalf("upstream argv = %v, want [list-windows]", argv)
				}
				out, err := exec.Command(bin, argv...).Output()
				var exit *exec.ExitError
				if !errors.As(err, &exit) || exit.ExitCode() != 1 {
					t.Fatalf("probe replay exit = %v, want exit status 1", err)
				}
				if string(out) != tc.output {
					t.Fatalf("probe replay stdout = %q, want %q", out, tc.output)
				}
				return out, err
			}
			_, outcome := a.health(false)
			if !proto.Is(outcome.err, tc.wantCode) || !strings.Contains(outcome.err.Error(), tc.wantMsg) {
				t.Fatalf("health error = %v, want %s containing %q", outcome.err, tc.wantCode, tc.wantMsg)
			}
			if outcome.transient != tc.transient {
				t.Fatalf("health transient = %t, want %t", outcome.transient, tc.transient)
			}
			if tc.transient && !strings.Contains(outcome.err.Error(), "docs/deploy.md") {
				t.Fatalf("health error = %v, want deployment guide link", outcome.err)
			}
			if calls != 1 {
				t.Fatalf("health probe calls = %d, want 1", calls)
			}
		})
	}
}

// 成功响应的 stdout 里有用户数据：窗口标题含 PERM_DENIED 只是标题，不是权限
// 缺失。探活只读结构化错误码（#449 C5）。改坏 healthProbeFailure 让它重新对
// 整段 stdout 做子串扫描会红。假上游回放真实录制 testdata/list_windows.json，
// 只把窗口标题换成 PERM_DENIED。
func TestHealthIgnoresPermDeniedInWindowTitles(t *testing.T) {
	recording, err := os.ReadFile("testdata/list_windows.json")
	if err != nil {
		t.Fatal(err)
	}
	payload := bytes.ReplaceAll(recording, []byte(`"title":""`), []byte(`"title":"PERM_DENIED"`))
	if bytes.Equal(payload, recording) {
		t.Fatal("recording has no empty title to replace")
	}
	bin := filepath.Join(t.TempDir(), "agent-desktop")
	script := "#!/bin/sh\ncat <<'ARU_REPLAY_EOF'\n" + string(payload) + "\nARU_REPLAY_EOF\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := New(Config{Bin: bin, SessionInteractive: func() (bool, error) { return true, nil }}).Health(); err != nil {
		t.Fatalf("health probe of a window titled PERM_DENIED: %v", err)
	}
}
