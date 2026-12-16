//go:build linux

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

func TestInstalledDesktopServiceSelection(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	xdg := filepath.Join(root, "xdg")
	install := filepath.Join(root, "install")
	for _, dir := range []string{home, install} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", xdg)
	calls := filepath.Join(root, "calls")
	t.Setenv("DESKTOP_CALLS", calls)
	aru := filepath.Join(install, "aru")
	built, err := os.ReadFile(aruBin)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(aru, built, 0700); err != nil {
		t.Fatal(err)
	}
	a, b, c := filepath.Join(root, "configured A"), filepath.Join(install, "agent-desktop"), filepath.Join(root, "default C")
	script := "#!/bin/sh\nprintf '%s %s\\n' \"$0\" \"$*\" >> \"$DESKTOP_CALLS\"\nprintf '{\"data\":[{\"id\":1,\"accessible\":false}]}\\n'\n"
	for _, path := range []string{a, b, c} {
		if err := os.WriteFile(path, []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	custom := filepath.Join(root, "custom data's directory")
	defdir := filepath.Join(xdg, "aru", "node")
	for _, item := range []struct{ dir, bin string }{{custom, a}, {defdir, c}} {
		cfg := node.NodeConfigFile{Gateway: "https://example.invalid", GatewayPin: "pin", Device: "device", DesktopBin: item.bin}
		if err := node.WriteNodeConfig(item.dir, cfg, "test-token"); err != nil {
			t.Fatal(err)
		}
	}
	config := filepath.Join(custom, node.NodeConfigFilename)
	def, err := node.SystemdUnit(node.ServiceSpec{ArUPath: aru, ConfigPath: config, DataDir: custom})
	if err != nil {
		t.Fatal(err)
	}
	unit := filepath.Join(home, ".config", "systemd", "user", "aru-node.service")
	if err := os.MkdirAll(filepath.Dir(unit), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unit, def, 0600); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) ([]byte, error) { t.Helper(); return exec.Command(aru, args...).CombinedOutput() }
	check := func(want, source string, args ...string) {
		t.Helper()
		out, _ := run(args...)
		var rep struct {
			Path   string `json:"desktop_path"`
			Source string `json:"desktop_source"`
		}
		if err := json.Unmarshal(out, &rep); err != nil || rep.Path != want || rep.Source != source {
			t.Errorf("args=%v report=%s error=%v want path=%q source=%q", args, out, err, want, source)
		}
	}
	check(a, "node.json", "node", "doctor")
	check(a, "node.json", "node", "doctor", "--data-dir", custom)
	check(b, "argument", "node", "doctor", "--data-dir", custom, "--desktop-bin", b)
	check(a, "node.json", "node", "doctor")
	// Execute the actual printed permission command with a quoted data directory.
	checkPermissions := checkNodePermissions(doctorDeps{}, custom)
	cmd := exec.Command("sh", "-c", checkPermissions.Next)
	cmd.Env = append(os.Environ(), "PATH="+install+":"+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "desktop_source=node.json") {
		t.Errorf("permission command %q output=%s err=%v", checkPermissions.Next, out, err)
	}

	before, err := os.ReadFile(calls)
	if err != nil || !strings.Contains(string(before), a+" list-windows\n") || !strings.Contains(string(before), a+" permissions --request\n") {
		t.Fatalf("calls=%q err=%v", before, err)
	}
	if err := os.Remove(a); err != nil {
		t.Fatal(err)
	}
	out, _ = run("node", "doctor")
	if !strings.Contains(string(out), "desktop-binary-not-found") || !strings.Contains(string(out), a) {
		t.Errorf("missing configured binary: %s", out)
	}
	recorded, err := os.ReadFile(calls)
	if err != nil || string(recorded) != string(before) || strings.Contains(string(recorded), c) {
		t.Errorf("unexpected calls=%q err=%v", recorded, err)
	}
	out, err = run("node", "request-permissions", "--data-dir", custom)
	if err == nil || !strings.Contains(string(out), "desktop-binary-not-found") || !strings.Contains(string(out), a) {
		t.Errorf("missing request output=%s err=%v", out, err)
	}
	if err := os.Remove(config); err != nil {
		t.Fatal(err)
	}
	out, err = run("node", "doctor")
	if err == nil || !strings.Contains(string(out), config) {
		t.Errorf("unreadable service config output=%s err=%v", out, err)
	}
	if err := os.WriteFile(unit, []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	out, err = run("node", "doctor")
	if err == nil || !strings.Contains(string(out), unit) {
		t.Errorf("broken service output=%s err=%v", out, err)
	}
	check(b, "argument", "node", "doctor", "--desktop-bin", b)
	if err := os.Remove(unit); err != nil {
		t.Fatal(err)
	}
	check(c, "node.json", "node", "doctor")
	if err := os.Remove(filepath.Join(defdir, node.NodeConfigFilename)); err != nil {
		t.Fatal(err)
	}
	check(b, "sibling", "node", "doctor")
	if err := os.Remove(b); err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(install, "bin")
	if err := os.MkdirAll(legacy, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacy, "agent-desktop"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	out, err = run("node", "doctor")
	if err == nil || !strings.Contains(string(out), "desktop-binary-not-found") || !strings.Contains(string(out), b) || !strings.Contains(string(out), "sibling") {
		t.Errorf("missing sibling output=%s err=%v", out, err)
	}
}
