package testfake_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/internal/testfake"
)

const printGoraceEnv = "ARU_TEST_PRINT_GORACE"

func TestMain(m *testing.M) {
	if os.Getenv(printGoraceEnv) == "1" {
		fmt.Print(os.Getenv("GORACE"))
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func envWithoutGorace(extra ...string) []string {
	out := make([]string, 0, len(os.Environ())+len(extra))
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GORACE=") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, extra...)
}

func TestWriteCommandGorace(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind string
		in   string
		set  bool
		want string
	}{
		{name: "desktop-unset", kind: testfake.KindDesktop, want: "atexit_sleep_ms=0"},
		{name: "desktop-existing", kind: testfake.KindDesktop, in: "halt_on_error=1", set: true, want: "halt_on_error=1 atexit_sleep_ms=0"},
		{name: "webbridge-unset", kind: testfake.KindWebBridge, want: ""},
		{name: "webbridge-existing", kind: testfake.KindWebBridge, in: "halt_on_error=1", set: true, want: "halt_on_error=1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := filepath.Join(t.TempDir(), tc.name)
			if err := testfake.WriteCommand(bin, tc.kind); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(bin)
			extra := []string{printGoraceEnv + "=1"}
			if tc.set {
				extra = append(extra, "GORACE="+tc.in)
			}
			cmd.Env = envWithoutGorace(extra...)
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("run wrapper: %v", err)
			}
			if got := string(out); got != tc.want {
				t.Fatalf("GORACE = %q, want %q", got, tc.want)
			}
		})
	}
}
