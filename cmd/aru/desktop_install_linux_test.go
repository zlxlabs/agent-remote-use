package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/node"
)

func TestInstalledDesktopCommands(t *testing.T) {
	root := t.TempDir()
	install := filepath.Join(root, "installed tools")
	if err := os.MkdirAll(install, 0700); err != nil {
		t.Fatal(err)
	}
	aru := filepath.Join(install, "aru")
	build := exec.Command("go", "build", "-o", aru, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v: %s", err, out)
	}
	log := filepath.Join(root, "calls")
	t.Setenv("DESKTOP_CALLS", log)
	script := "#!/bin/sh\nprintf '%s\\n' \"$0 $*\" >> \"$DESKTOP_CALLS\"\nif [ \"$1\" = permissions ]; then exit 7; fi\nprintf '{\"data\":[]}\\n'\n"
	desktop := filepath.Join(install, "agent-desktop")
	if err := os.WriteFile(desktop, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) ([]byte, error) { t.Helper(); return exec.Command(aru, args...).CombinedOutput() }
	t.Run("doctor finds installed sibling", func(t *testing.T) {
		out, _ := run("node", "doctor")
		var report node.DoctorReport
		if err := json.Unmarshal(out, &report); err != nil {
			t.Fatalf("report: %v: %s", err, out)
		}
		if report.DesktopPath != desktop {
			t.Fatalf("desktop_path=%q want %q; output=%s", report.DesktopPath, desktop, out)
		}
		calls, err := os.ReadFile(log)
		if err != nil || !strings.Contains(string(calls), desktop+" list-windows") {
			t.Fatalf("calls=%q err=%v", calls, err)
		}
	})
	t.Run("request invokes installed sibling", func(t *testing.T) {
		out, err := run("node", "request-permissions")
		exit, ok := err.(*exec.ExitError)
		if !ok || exit.ExitCode() != 7 {
			t.Fatalf("exit=%v output=%s", err, out)
		}
		calls, err := os.ReadFile(log)
		if err != nil || !strings.Contains(string(calls), desktop+" permissions --request\n") {
			t.Fatalf("calls=%q err=%v", calls, err)
		}
	})
	t.Run("config and explicit priority and printed next command", func(t *testing.T) {
		data := filepath.Join(root, "node data's directory")
		configured := filepath.Join(root, "configured desktop")
		explicit := filepath.Join(root, "explicit desktop")
		for _, name := range []string{configured, explicit} {
			if err := os.WriteFile(name, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
		}
		cfg := node.NodeConfigFile{Gateway: "https://example.invalid", GatewayPin: "pin", Device: "device", DesktopBin: configured}
		if err := node.WriteNodeConfig(data, cfg, "test-token"); err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			args []string
			want string
		}{
			{[]string{"node", "doctor", "--data-dir", data}, configured},
			{[]string{"node", "doctor", "--data-dir", data, "--desktop-bin", explicit}, explicit},
		} {
			out, _ := run(tc.args...)
			var report node.DoctorReport
			if err := json.Unmarshal(out, &report); err != nil || report.DesktopPath != tc.want {
				t.Fatalf("report=%s err=%v want=%s", out, err, tc.want)
			}
		}
		check := checkNodePermissions(doctorDeps{}, data)
		printed := renderDoctorText(&doctorReport{Checks: []doctorCheck{check}})
		start := strings.Index(printed, "下一步：")
		if start < 0 {
			t.Fatalf("no next command: %s", printed)
		}
		end := strings.Index(printed[start:], "）")
		if end < 0 {
			t.Fatalf("no next command: %s", printed)
		}
		next := printed[start+len("下一步：") : start+end]
		cmd := exec.Command("sh", "-c", next)
		cmd.Env = append(os.Environ(), "PATH="+install+":"+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		exit, ok := err.(*exec.ExitError)
		if !ok || exit.ExitCode() != 7 {
			t.Fatalf("next=%q exit=%v output=%s", next, err, out)
		}
		calls, err := os.ReadFile(log)
		if err != nil || !strings.HasSuffix(string(calls), configured+" permissions --request\n") {
			t.Fatalf("calls=%q err=%v", calls, err)
		}
		if err := os.WriteFile(filepath.Join(data, node.NodeConfigFilename), []byte("{"), 0600); err != nil {
			t.Fatal(err)
		}
		out, err = run("node", "request-permissions", "--data-dir", data)
		if err == nil || !strings.Contains(string(out), "not valid json") {
			t.Fatalf("malformed config: %s, %v", out, err)
		}
	})
	t.Run("missing sibling and legacy bin", func(t *testing.T) {
		if err := os.Rename(desktop, filepath.Join(root, "removed")); err != nil {
			t.Fatal(err)
		}
		legacy := filepath.Join(install, "bin")
		if err := os.MkdirAll(legacy, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(legacy, "agent-desktop"), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
		out, _ := run("node", "doctor")
		var report node.DoctorReport
		if err := json.Unmarshal(out, &report); err != nil {
			t.Fatalf("report: %v: %s", err, out)
		}
		if report.Permission != "unknown" || report.DeviceStatus == "permission_missing" || !strings.Contains(strings.Join(report.Fixes, " "), desktop) || !strings.Contains(strings.Join(report.Fixes, " "), "desktop-binary-not-found") {
			t.Fatalf("missing report: %s", out)
		}
		out, err := run("node", "request-permissions")
		if err == nil || !strings.Contains(string(out), desktop) || strings.Contains(strings.ToLower(string(out)), "permission_missing") {
			t.Fatalf("missing request: %s, %v", out, err)
		}
	})

}
