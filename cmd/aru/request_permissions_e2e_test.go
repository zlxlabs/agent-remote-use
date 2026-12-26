package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/zlxlabs/agent-remote-use/node"
)

func TestRequestPermissionsPassesThroughArgvAndExit(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		exit int
		body string
	}{
		{"ok", 0, `{"ok":true,"requested":true}`},
		{"denied", 3, `{"ok":false,"error":{"code":"PERM_DENIED"}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
				t.Fatal(err)
			}
			argvLog := filepath.Join(t.TempDir(), "argv.log")
			script := "#!/bin/sh\nprintf '%s\\n' \"$*\" > \"$ARU_ARGV_LOG\"\nprintf '%s\\n' \"$ARU_FAKE_BODY\"\nexit \"$ARU_FAKE_EXIT\"\n"
			if err := os.WriteFile(filepath.Join(dir, "bin", "agent-desktop"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			cfg := node.NodeConfigFile{Gateway: "https://example.invalid", GatewayPin: "pin", Device: "device", DesktopBin: filepath.Join(dir, "bin", "agent-desktop")}
			if err := node.WriteNodeConfig(dir, cfg, "test-token"); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(aruBin, "node", "request-permissions", "--data-dir", dir)
			cmd.Env = append(os.Environ(),
				"ARU_ARGV_LOG="+argvLog,
				"ARU_FAKE_BODY="+tc.body,
				"ARU_FAKE_EXIT="+strconv.Itoa(tc.exit),
			)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			if tc.exit == 0 {
				if err != nil {
					t.Fatalf("exit=%v output=%s, want 0", err, out)
				}
			} else {
				ee, ok := err.(*exec.ExitError)
				if !ok || ee.ExitCode() != tc.exit {
					t.Fatalf("err=%v output=%s, want exit %d", err, out, tc.exit)
				}
			}
			if string(out) != tc.body+"\n" {
				t.Fatalf("stdout=%q, want upstream JSON %q", out, tc.body)
			}
			wantPath := filepath.Join(dir, "bin", "agent-desktop")
			if stderr.String() != "desktop_path="+wantPath+" desktop_source=node.json\n" {
				t.Fatalf("stderr=%q, want path %q and node.json source", stderr.String(), wantPath)
			}
			argv, err := os.ReadFile(argvLog)
			if err != nil {
				t.Fatal(err)
			}
			if string(argv) != "permissions --request\n" {
				t.Fatalf("actual argv=%q, want permissions --request", argv)
			}
		})
	}
}
