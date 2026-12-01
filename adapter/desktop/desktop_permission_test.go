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
		name, output, wantCode, wantMsg string
		transient                       bool
	}{
		{"ax_error -25211", string(fixture), proto.PERMISSION_MISSING, "authorization does not match the current program", true},
		{"other surface read with safe retry", string(otherAX), proto.TOOL_UNAVAILABLE, "temporary accessibility surface read failure", false},
		{"surface read without safe retry", `{"error":{"code":"PERM_DENIED","details":{"kind":"surface_read"}}}`, proto.PERMISSION_MISSING, "PERM_DENIED", false},
		{"ordinary permission denial", `{"error":{"code":"PERM_DENIED"}}`, proto.PERMISSION_MISSING, "PERM_DENIED", false},
		// 非 JSON 旧输出的合成样例，只由子串兼容分支提取。
		{"legacy non-JSON permission denial", "PERM_DENIED: accessibility is disabled\n", proto.PERMISSION_MISSING, "list-windows: PERM_DENIED: accessibility is disabled", false},
	}
	bin := buildFake(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			replay := filepath.Join(dir, "stdout")
			if err := os.WriteFile(replay, []byte(tc.output), 0600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("ARU_FAKE_MODE", "probe-error-file")
			t.Setenv("ARU_DESKTOP_PROBE_ERROR_FILE", replay)
			t.Setenv("ARU_ARGV_FILE", filepath.Join(dir, "argv.bin"))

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
