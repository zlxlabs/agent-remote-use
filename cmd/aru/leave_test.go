package main

import (
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/zlxlabs/agent-remote-use/node"
	"github.com/zlxlabs/agent-remote-use/proto"
)

type leaveTestRunner struct {
	calls [][]string
}

func (r *leaveTestRunner) Run(name string, args ...string) ([]byte, error) {
	r.calls = append(r.calls, append([]string{name}, args...))
	return nil, nil
}

func prepareLeaveConfig(t *testing.T, dir, token string) (string, string) {
	t.Helper()
	config := filepath.Join(dir, node.NodeConfigFilename)
	if err := node.WriteNodeConfig(dir, node.NodeConfigFile{
		Gateway: "https://gateway.test", GatewayPin: "sha256:" + strings.Repeat("a", 64),
		Device: "device-a",
	}, token); err != nil {
		t.Fatal(err)
	}
	return config, filepath.Join(dir, node.NodeTokenFilename)
}

func TestLeaveUninstallsServiceAndOnlyRemovesNodeFilesAfterRemoteSuccess(t *testing.T) {
	dir, home := t.TempDir(), t.TempDir()
	config, tokenPath := prepareLeaveConfig(t, dir, "secret-node-token")
	preserved := filepath.Join(dir, "webbridge.json")
	if err := os.WriteFile(preserved, []byte(`{"profiles":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	unit := filepath.Join(home, ".config", "systemd", "user", "aru-node.service")
	if err := os.MkdirAll(filepath.Dir(unit), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unit, []byte("unit"), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := &leaveTestRunner{}
	remoteCalled := false
	deps := leaveDeps{
		goos: "linux", home: func() (string, error) { return home, nil }, runner: runner,
		remove: func(gateway, pin, token string) error {
			remoteCalled = true
			if gateway != "https://gateway.test" || pin != "sha256:"+strings.Repeat("a", 64) || token != "secret-node-token" {
				t.Fatalf("remote endpoint args gateway=%q pin=%q token=%q", gateway, pin, token)
			}
			for _, path := range []string{config, tokenPath, unit} {
				if _, err := os.Stat(path); err != nil {
					t.Fatalf("local state removed before remote success: %s: %v", path, err)
				}
			}
			return nil
		},
	}
	var stdout, stderr strings.Builder
	if code := runLeaveWithDeps([]string{"--config", config}, deps, &stdout, &stderr); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	if !remoteCalled {
		t.Fatal("remote leave not called")
	}
	if !reflect.DeepEqual(runner.calls, [][]string{{"systemctl", "--user", "disable", "--now", "aru-node.service"}, {"systemctl", "--user", "daemon-reload"}}) {
		t.Fatalf("service argv=%v", runner.calls)
	}
	for _, path := range []string{config, tokenPath, unit} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("node file/service remains %s: %v", path, err)
		}
	}
	if _, err := os.Stat(preserved); err != nil {
		t.Fatalf("non-node data was removed: %v", err)
	}
	if !strings.Contains(stdout.String(), dir) || strings.Contains(stderr.String(), "secret-node-token") {
		t.Fatalf("output missing retained directory or leaks token; stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}

func TestLeaveRemoteRejectionLeavesLocalFilesUntouched(t *testing.T) {
	dir := t.TempDir()
	config, tokenPath := prepareLeaveConfig(t, dir, "node-secret")
	deps := leaveDeps{
		goos: "linux", home: func() (string, error) { return t.TempDir(), nil }, runner: &leaveTestRunner{},
		remove: func(string, string, string) error {
			return proto.NewError(proto.CONFLICT, "active lease held by agent")
		},
	}
	var stdout, stderr strings.Builder
	if code := runLeaveWithDeps([]string{"--config", config}, deps, &stdout, &stderr); code == 0 {
		t.Fatal("remote rejection returned success")
	}
	for _, path := range []string{config, tokenPath} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("remote rejection removed %s: %v", path, err)
		}
	}
	if !strings.Contains(stderr.String(), "CONFLICT: active lease held by agent") {
		t.Fatalf("error not preserved: %q", stderr.String())
	}
}

func TestLeaveUnauthorizedContinuesLocalUninstall(t *testing.T) {
	dir := t.TempDir()
	config, tokenPath := prepareLeaveConfig(t, dir, "revoked-token")
	preserved := filepath.Join(dir, "cua.json")
	if err := os.WriteFile(preserved, []byte(`{"profiles":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	deps := leaveDeps{
		goos: "linux", home: func() (string, error) { return t.TempDir(), nil }, runner: &leaveTestRunner{},
		remove: func(string, string, string) error {
			return proto.NewError(proto.UNAUTHORIZED, "revoked token")
		},
	}
	var stdout, stderr strings.Builder
	if code := runLeaveWithDeps([]string{"--config", config}, deps, &stdout, &stderr); code != 0 {
		t.Fatalf("UNAUTHORIZED exit=%d stderr=%q", code, stderr.String())
	}
	for _, path := range []string{config, tokenPath} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("UNAUTHORIZED did not finish local removal of %s: %v", path, err)
		}
	}
	if _, err := os.Stat(preserved); err != nil {
		t.Fatalf("UNAUTHORIZED removed unrelated data: %v", err)
	}
	if !strings.Contains(stdout.String(), "控制端已吊销该节点令牌，继续本地卸载") {
		t.Fatalf("missing revoked-token continuation notice: %q", stdout.String())
	}
}

func TestLeaveUnreachableRemovesLocalFilesAndPrintsAdminCompensation(t *testing.T) {
	dir := t.TempDir()
	config, tokenPath := prepareLeaveConfig(t, dir, "offline-token")
	deps := leaveDeps{
		goos: "linux", home: func() (string, error) { return t.TempDir(), nil }, runner: &leaveTestRunner{},
		remove: func(string, string, string) error {
			return &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
		},
	}
	var stdout, stderr strings.Builder
	if code := runLeaveWithDeps([]string{"--config", config}, deps, &stdout, &stderr); code == 0 {
		t.Fatal("unreachable gateway returned success")
	}
	for _, path := range []string{config, tokenPath} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("local node file remains %s: %v", path, err)
		}
	}
	for _, want := range []string{"本地已移除，控制端仍待吊销", "aru admin device remove --name device-a", dir} {
		if !strings.Contains(stderr.String(), want) {
			t.Fatalf("stderr=%q missing %q", stderr.String(), want)
		}
	}
}

func TestLeaveLocatesExplicitThenInstalledThenDefaultConfig(t *testing.T) {
	home := t.TempDir()
	installedDir := t.TempDir()
	installedConfig := filepath.Join(installedDir, node.NodeConfigFilename)
	if err := node.WriteNodeConfig(installedDir, node.NodeConfigFile{
		Gateway: "https://gw", GatewayPin: "pin", Device: "installed",
	}, "installed-token"); err != nil {
		t.Fatal(err)
	}
	unit := filepath.Join(home, ".config", "systemd", "user", "aru-node.service")
	if err := os.MkdirAll(filepath.Dir(unit), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unit, []byte("[Service]\nExecStart=\"/aru\" node run --config \""+installedConfig+"\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	deps := leaveDeps{goos: "linux", home: func() (string, error) { return home, nil }}
	explicit := filepath.Join(t.TempDir(), "explicit.json")
	if err := os.WriteFile(explicit, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := leaveLocateConfig(deps, explicit)
	if err != nil || got != explicit {
		t.Fatalf("explicit config=%q err=%v", got, err)
	}
	got, err = leaveLocateConfig(deps, "")
	if err != nil || got != installedConfig {
		t.Fatalf("installed config=%q err=%v", got, err)
	}
	if err := os.Remove(unit); err != nil {
		t.Fatal(err)
	}
	xdg := t.TempDir()
	t.Setenv("XDG_DATA_HOME", xdg)
	got, err = leaveLocateConfig(deps, "")
	want := filepath.Join(xdg, "aru", "node", node.NodeConfigFilename)
	if err != nil || got != want {
		t.Fatalf("default config=%q want=%q err=%v", got, want, err)
	}
}

func TestLeaveDoesNotTreatRemoteApplicationErrorsAsUnreachable(t *testing.T) {
	if leaveGatewayUnreachable(proto.NewError(proto.UNAUTHORIZED, "invalid token")) {
		t.Fatal("authorization rejection classified as unreachable")
	}
	if !leaveGatewayUnreachable(&net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}) {
		t.Fatal("connection refusal not classified as unreachable")
	}
}

func TestLeaveConfigLocatorPropagatesInstalledDefinitionFailure(t *testing.T) {
	home := t.TempDir()
	unit := filepath.Join(home, ".config", "systemd", "user", "aru-node.service")
	if err := os.MkdirAll(filepath.Dir(unit), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unit, []byte("broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := leaveLocateConfig(leaveDeps{goos: "linux", home: func() (string, error) { return home, nil }}, "")
	if err == nil || !strings.Contains(err.Error(), "ExecStart") {
		t.Fatalf("malformed service definition err=%v", err)
	}
}
