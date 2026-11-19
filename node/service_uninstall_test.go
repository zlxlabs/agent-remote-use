package node

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

type uninstallCommand struct {
	name string
	args []string
}

type uninstallRunner struct {
	calls []uninstallCommand
	fail  int
}

func (r *uninstallRunner) Run(name string, args ...string) ([]byte, error) {
	r.calls = append(r.calls, uninstallCommand{name: name, args: append([]string(nil), args...)})
	if r.fail == len(r.calls) {
		return nil, errors.New("command failed")
	}
	return nil, nil
}

func TestUninstallNodeServiceRunsPlatformCommandsAndRemovesDefinition(t *testing.T) {
	for _, tc := range []struct {
		goos string
		want []uninstallCommand
	}{
		{goos: "darwin", want: []uninstallCommand{{name: "launchctl", args: []string{"bootout", "gui/501"}}}},
		{goos: "windows", want: []uninstallCommand{
			{name: "schtasks", args: []string{"/End", "/TN", "aru-node"}},
			{name: "schtasks", args: []string{"/Delete", "/F", "/TN", "aru-node"}},
		}},
		{goos: "linux", want: []uninstallCommand{
			{name: "systemctl", args: []string{"--user", "disable", "--now", "aru-node.service"}},
			{name: "systemctl", args: []string{"--user", "daemon-reload"}},
		}},
	} {
		t.Run(tc.goos, func(t *testing.T) {
			home, dataDir := t.TempDir(), t.TempDir()
			var definition string
			switch tc.goos {
			case "darwin":
				definition = filepath.Join(home, "Library", "LaunchAgents", nodeServiceLabel+".plist")
			case "windows":
				definition = filepath.Join(dataDir, nodeServiceName+".task.xml")
			case "linux":
				definition = filepath.Join(home, ".config", "systemd", "user", nodeServiceName+".service")
			}
			if err := os.MkdirAll(filepath.Dir(definition), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(definition, []byte("definition"), 0o600); err != nil {
				t.Fatal(err)
			}
			runner := &uninstallRunner{}
			if err := UninstallNodeService(ServiceUninstallOptions{Goos: tc.goos, HomeDir: home, DataDir: dataDir, UID: 501, Runner: runner}); err != nil {
				t.Fatal(err)
			}
			want := tc.want
			if tc.goos == "darwin" {
				want[0].args = append(want[0].args, definition)
			}
			if !reflect.DeepEqual(runner.calls, want) {
				t.Fatalf("argv=%+v want=%+v", runner.calls, want)
			}
			if _, err := os.Stat(definition); !os.IsNotExist(err) {
				t.Fatalf("service definition still exists: %v", err)
			}
		})
	}
}

func TestUninstallNodeServiceNoDefinitionDoesNotRunCommands(t *testing.T) {
	runner := &uninstallRunner{}
	if err := UninstallNodeService(ServiceUninstallOptions{Goos: "linux", HomeDir: t.TempDir(), Runner: runner}); err != nil {
		t.Fatal(err)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("commands=%+v want none", runner.calls)
	}
}

func TestUninstallNodeServiceCommandFailureKeepsDefinition(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".config", "systemd", "user", nodeServiceName+".service")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("unit"), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := &uninstallRunner{fail: 1}
	if err := UninstallNodeService(ServiceUninstallOptions{Goos: "linux", HomeDir: home, Runner: runner}); err == nil {
		t.Fatal("expected systemctl failure")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("definition removed after failed stop: %v", err)
	}
}
