package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/node"
)

func TestRequestPermissionsPassesThroughArgvAndExit(t *testing.T) {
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
			dir := t.TempDir()
			argvLog := filepath.Join(t.TempDir(), "argv.log")
			script := "#!/bin/sh\nprintf '%s\\n' \"$*\" > \"$ARU_ARGV_LOG\"\nprintf '%s\\n' \"$ARU_FAKE_BODY\"\nexit \"$ARU_FAKE_EXIT\"\n"
			bin := filepath.Join(dir, "agent-desktop")
			if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			cfg := node.NodeConfigFile{Gateway: "https://example.invalid", GatewayPin: "pin", Device: "device", DesktopBin: bin}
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
			if !strings.Contains(stderr.String(), "desktop_path="+bin) || !strings.Contains(stderr.String(), "desktop_source=node.json") {
				t.Fatalf("stderr=%q", stderr.String())
			}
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
			if strings.TrimSpace(string(out)) != tc.body {
				t.Fatalf("stdout=%q, want upstream JSON %q", out, tc.body)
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
