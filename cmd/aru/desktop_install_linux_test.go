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
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "xdg"))
	install := filepath.Join(root, "installed tools")
	if err := os.MkdirAll(install, 0700); err != nil {
		t.Fatal(err)
	}
	aru := filepath.Join(install, "aru")
	built, err := os.ReadFile(aruBin)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(aru, built, 0700); err != nil {
		t.Fatal(err)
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
		if report.DesktopPath != desktop || report.DesktopSource != "sibling" {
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
			args   []string
			want   string
			source string
		}{
			{[]string{"node", "doctor", "--data-dir", data}, configured, "node.json"},
			{[]string{"node", "doctor", "--data-dir", data, "--desktop-bin", explicit}, explicit, "argument"},
		} {
			out, _ := run(tc.args...)
			var report node.DoctorReport
			if err := json.Unmarshal(out, &report); err != nil || report.DesktopPath != tc.want || report.DesktopSource != tc.source {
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

func TestDefaultNodeConfigSelectsDesktop(t *testing.T) {
	root := t.TempDir()
	install := filepath.Join(root, "install")
	if err := os.MkdirAll(install, 0700); err != nil {
		t.Fatal(err)
	}
	aru := filepath.Join(install, "aru")
	built, err := os.ReadFile(aruBin)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(aru, built, 0700); err != nil {
		t.Fatal(err)
	}
	xdg := filepath.Join(root, "data")
	data := filepath.Join(xdg, "aru", "node")
	t.Setenv("XDG_DATA_HOME", xdg)
	calls := filepath.Join(root, "calls")
	t.Setenv("DESKTOP_CALLS", calls)
	a := filepath.Join(root, "configured desktop")
	b := filepath.Join(install, "agent-desktop")
	script := "#!/bin/sh\nprintf '%s %s\\n' \"$0\" \"$*\" >> \"$DESKTOP_CALLS\"\nif [ \"$1\" = permissions ]; then exit 7; fi\nprintf '{\"data\":[]}\\n'\n"
	for _, path := range []string{a, b} {
		if err := os.WriteFile(path, []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	cfg := node.NodeConfigFile{Gateway: "https://example.invalid", GatewayPin: "pin", Device: "device", DesktopBin: a}
	if err := node.WriteNodeConfig(data, cfg, "test-token"); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) ([]byte, error) { t.Helper(); return exec.Command(aru, args...).CombinedOutput() }
	out, _ := run("node", "doctor")
	var report struct {
		DesktopPath   string `json:"desktop_path"`
		DesktopSource string `json:"desktop_source"`
	}
	if err := json.Unmarshal(out, &report); err != nil || report.DesktopPath != a || report.DesktopSource != "node.json" {
		t.Errorf("doctor=%s err=%v", out, err)
	}
	out, err = run("node", "request-permissions")
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 7 || !strings.Contains(string(out), a) || !strings.Contains(string(out), "node.json") {
		t.Errorf("request=%s err=%v", out, err)
	}
	recorded, err := os.ReadFile(calls)
	if err != nil || !strings.Contains(string(recorded), a+" list-windows\n") || !strings.Contains(string(recorded), a+" permissions --request\n") || strings.Contains(string(recorded), b) {
		t.Errorf("calls=%q err=%v", recorded, err)
	}
	if err := os.Remove(a); err != nil {
		t.Fatal(err)
	}
	out, _ = run("node", "doctor")
	if !strings.Contains(string(out), "desktop-binary-not-found") || !strings.Contains(string(out), a) || !strings.Contains(string(out), "node.json") {
		t.Errorf("missing doctor=%s", out)
	}
	out, err = run("node", "request-permissions")
	if err == nil || !strings.Contains(string(out), "desktop-binary-not-found") || !strings.Contains(string(out), a) || !strings.Contains(string(out), "node.json") {
		t.Errorf("missing request=%s err=%v", out, err)
	}
	recorded, err = os.ReadFile(calls)
	if err != nil || strings.Contains(string(recorded), b) {
		t.Errorf("unexpected fallback calls=%q err=%v", recorded, err)
	}
	cfg.DesktopBin = ""
	if err := node.WriteNodeConfig(data, cfg, "test-token"); err != nil {
		t.Fatal(err)
	}
	out, _ = run("node", "doctor")
	if err := json.Unmarshal(out, &report); err != nil || report.DesktopPath != b || report.DesktopSource != "sibling" {
		t.Errorf("empty config doctor=%s err=%v", out, err)
	}
	if err := os.WriteFile(filepath.Join(data, node.NodeConfigFilename), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"node", "doctor"}, {"node", "request-permissions"}} {
		out, err := run(args...)
		if err == nil || !strings.Contains(string(out), "not valid json") {
			t.Errorf("invalid config %v: %s err=%v", args, out, err)
		}
	}
	for _, args := range [][]string{{"node", "doctor"}, {"node", "request-permissions"}} {
		cmd := exec.Command(aru, args...)
		for _, entry := range os.Environ() {
			if !strings.HasPrefix(entry, "HOME=") && !strings.HasPrefix(entry, "XDG_DATA_HOME=") {
				cmd.Env = append(cmd.Env, entry)
			}
		}
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), "HOME") {
			t.Errorf("missing default dir %v: %s err=%v", args, out, err)
		}
	}

}
