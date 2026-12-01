package desktop

import (
	"bytes"
	"errors"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

func TestFakeDesktopReplayMode(t *testing.T) {
	const unknown = "misspelled-replay-mode"
	for _, tc := range []struct {
		name, mode string
		unset      bool
	}{
		{name: "unset", unset: true},
		{name: "empty"},
		{name: "unknown", mode: unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(buildFake(t), "list-windows")
			cmd.Env = slices.DeleteFunc(cmd.Environ(), func(entry string) bool {
				return strings.HasPrefix(entry, "ARU_FAKE_MODE=")
			})
			if !tc.unset {
				cmd.Env = append(cmd.Env, "ARU_FAKE_MODE="+tc.mode)
			}
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			stdout, err := cmd.Output()
			if tc.mode == "" {
				if err != nil || string(stdout) != `{"ok":true}` {
					t.Fatalf("default replay: exit=%v, stdout=%q, stderr=%q", err, stdout, stderr.Bytes())
				}
				return
			}
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() <= 0 || !bytes.Contains(stderr.Bytes(), []byte(tc.mode)) || len(stdout) != 0 {
				t.Fatalf("want nonzero exit and mode %q in stderr without stdout, got exit=%v, stdout=%q, stderr=%q", tc.mode, err, stdout, stderr.Bytes())
			}
		})
	}
}
