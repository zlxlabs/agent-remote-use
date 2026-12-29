package main

import (
	"bytes"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/internal/hostsvc"
)

type upInstallTestRunner struct {
	calls [][]string
	run   func(name string, args ...string) ([]byte, error)
}

func (r *upInstallTestRunner) Run(name string, args ...string) ([]byte, error) {
	call := append([]string{name}, args...)
	r.calls = append(r.calls, call)
	if r.run != nil {
		return r.run(name, args...)
	}
	return nil, nil
}

func TestRunUpInstallE2EUsesTLSServiceAndPinnedReadiness(t *testing.T) {
	home := t.TempDir()
	configHome := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "gateway")
	port := reserveTCPPort(t, netip.MustParseAddr("127.0.0.1"))
	listen := netip.MustParseAddr("127.0.0.1")
	var service *exec.Cmd
	runner := &upInstallTestRunner{}
	runner.run = func(name string, args ...string) ([]byte, error) {
		if name == "systemctl" && len(args) == 4 && args[0] == "--user" && args[1] == "enable" && args[2] == "--now" {
			gatewayArgs := []string{"gateway", "run", "--tls", "--listen", netip.AddrPortFrom(listen, uint16(port)).String(), "--data-dir", dataDir}
			service = exec.Command(aruBin, gatewayArgs...)
			service.Stdout = io.Discard
			service.Stderr = io.Discard
			if err := service.Start(); err != nil {
				return nil, err
			}
			t.Cleanup(func() {
				if service.Process != nil {
					_ = service.Process.Kill()
					_, _ = service.Process.Wait()
				}
			})
		}
		return nil, nil
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", configHome)
	hooks := upInstallHooks{goos: "linux", homeDir: home, executable: aruBin, runner: runner}
	candidates := func() ([]netip.Addr, error) { return []netip.Addr{listen}, nil }
	if code := runUpWithHooks([]string{"--install", "--data-dir", dataDir, "--port", fmt.Sprint(port)}, candidates, hooks); code != 0 {
		t.Fatalf("aru up --install returned %d", code)
	}
	if service == nil {
		t.Fatal("fake systemctl did not start the test gateway")
	}

	listenFile, err := readControlListenFile(filepath.Join(dataDir, "listen.json"))
	if err != nil {
		t.Fatal(err)
	}
	config, exists, err := readControlConfig(filepath.Join(configHome, "aru", "config.json"))
	if err != nil || !exists {
		t.Fatalf("read control config exists=%v err=%v", exists, err)
	}
	unitPath := filepath.Join(home, ".config", "systemd", "user", gatewayServiceName)
	unit, err := os.ReadFile(unitPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(unit, []byte("ExecStart=\""+aruBin+"\" \"gateway\" \"run\" \"--tls\"")) {
		t.Fatalf("actual service unit is missing absolute aru gateway TLS command:\n%s", unit)
	}
	for _, addr := range listenFile.Listen {
		if !bytes.Contains(unit, []byte(systemdQuoteForTest("--listen")+" "+systemdQuoteForTest(addr))) {
			t.Errorf("actual service unit is missing listen address %q:\n%s", addr, unit)
		}
	}
	if !bytes.Contains(unit, []byte(systemdQuoteForTest("--data-dir")+" "+systemdQuoteForTest(dataDir))) {
		t.Fatalf("actual service unit is missing the same data directory %q:\n%s", dataDir, unit)
	}
	logPath := filepath.Join(dataDir, "logs", "gateway.log")
	for _, key := range []string{"StandardOutput", "StandardError"} {
		if !bytes.Contains(unit, []byte(key+"=append:"+logPath+"\n")) {
			t.Errorf("actual service unit must contain unquoted %s append path %q:\n%s", key, logPath, unit)
		}
	}
	token, err := os.ReadFile(resolvedTokenPath(filepath.Join(configHome, "aru", "config.json"), config.TokenFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{config.GatewayPin, strings.TrimSpace(string(token))} {
		if secret == "" || bytes.Contains(unit, []byte(secret)) {
			t.Fatalf("service definition contains pin/token or empty secret fixture: %q", secret)
		}
	}
	mode, err := os.Stat(unitPath)
	if err != nil {
		t.Fatal(err)
	}
	if mode.Mode().Perm() != 0o600 {
		t.Fatalf("systemd unit mode=%#o, want 0600", mode.Mode().Perm())
	}
	wantCalls := [][]string{
		{"systemctl", "--user", "daemon-reload"},
		{"systemctl", "--user", "enable", "--now", gatewayServiceName},
	}
	if fmt.Sprint(runner.calls) != fmt.Sprint(wantCalls) {
		t.Fatalf("actual service-manager argv=%q, want %q", runner.calls, wantCalls)
	}
}

func TestRunUpInstallAndRunAreMutuallyExclusive(t *testing.T) {
	called := false
	candidates := func() ([]netip.Addr, error) {
		called = true
		return nil, nil
	}
	if code := runUpWithHooks([]string{"--install", "--run"}, candidates, upInstallHooks{}); code != 2 {
		t.Fatalf("aru up --install --run returned %d, want argument error 2", code)
	}
	if called {
		t.Fatal("mutually exclusive arguments must be rejected before interface discovery")
	}
}

func TestRunUpInstallTimeoutPrintsServiceLogPath(t *testing.T) {
	home := t.TempDir()
	configHome := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "gateway")
	port := reserveTCPPort(t, netip.MustParseAddr("127.0.0.1"))
	runner := &upInstallTestRunner{}
	clock := time.Now()
	hooks := upInstallHooks{
		goos:    "linux",
		homeDir: home,
		runner:  runner,
		now:     func() time.Time { return clock },
		wait:    func(d time.Duration) { clock = clock.Add(d) },
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", configHome)
	stderr := captureUpStderr(t, func() {
		candidates := func() ([]netip.Addr, error) { return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil }
		if code := runUpWithHooks([]string{"--install", "--data-dir", dataDir, "--port", fmt.Sprint(port)}, candidates, hooks); code != 1 {
			t.Errorf("aru up --install timeout returned %d, want 1", code)
		}
	})
	wantLog := filepath.Join(dataDir, "logs", "gateway.log")
	if !strings.Contains(stderr, "gateway-service-not-ready") || !strings.Contains(stderr, wantLog) {
		t.Fatalf("timeout error=%q, want not-ready diagnostic and service log path %q", stderr, wantLog)
	}
	wantCalls := [][]string{
		{"systemctl", "--user", "daemon-reload"},
		{"systemctl", "--user", "enable", "--now", gatewayServiceName},
	}
	if fmt.Sprint(runner.calls) != fmt.Sprint(wantCalls) {
		t.Fatalf("timeout caused extra install commands: argv=%q, want %q", runner.calls, wantCalls)
	}
}

func TestInstallUpLaunchAgentBootsOutLoadedService(t *testing.T) {
	home := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "gateway")
	definitionPath := filepath.Join(home, "Library", "LaunchAgents", gatewayServiceLabel+".plist")
	if err := os.MkdirAll(filepath.Dir(definitionPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(definitionPath, []byte("old definition"), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := &upInstallTestRunner{run: func(name string, args ...string) ([]byte, error) {
		if name == "launchctl" && len(args) == 1 && args[0] == "list" {
			return []byte("123 0 " + gatewayServiceLabel + "\n"), nil
		}
		return nil, nil
	}}
	args := gatewayServiceArgs("/Applications/aru & tools/aru", []string{"100.64.0.2:8443", "192.168.1.5:8443"}, dataDir)
	if err := hostsvc.InstallGatewayLaunchAgent(home, 501, dataDir, args, runner); err != nil {
		t.Fatal(err)
	}
	definition, err := os.ReadFile(definitionPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{"gateway", "run", "--tls", "100.64.0.2:8443", "192.168.1.5:8443", dataDir, "&amp;"} {
		if !bytes.Contains(definition, []byte(part)) {
			t.Errorf("actual plist bytes missing %q:\n%s", part, definition)
		}
	}
	mode, err := os.Stat(definitionPath)
	if err != nil {
		t.Fatal(err)
	}
	if mode.Mode().Perm() != 0o600 {
		t.Fatalf("LaunchAgent plist mode=%#o, want 0600", mode.Mode().Perm())
	}
	want := [][]string{
		{"launchctl", "list"},
		{"launchctl", "bootout", "gui/501/" + gatewayServiceLabel},
		{"launchctl", "bootstrap", "gui/501", definitionPath},
	}
	if fmt.Sprint(runner.calls) != fmt.Sprint(want) {
		t.Fatalf("actual launchctl argv=%q, want %q", runner.calls, want)
	}
}

func TestInstallUpSystemdRestartsExistingService(t *testing.T) {
	home := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "gateway")
	unitPath := filepath.Join(home, ".config", "systemd", "user", gatewayServiceName)
	if err := os.MkdirAll(filepath.Dir(unitPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unitPath, []byte("old unit"), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := &upInstallTestRunner{}
	args := gatewayServiceArgs("/usr/bin/aru", []string{"100.64.0.2:8443"}, dataDir)
	if err := hostsvc.InstallGatewaySystemdUser(home, dataDir, args, runner); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"systemctl", "--user", "daemon-reload"},
		{"systemctl", "--user", "restart", gatewayServiceName},
	}
	if fmt.Sprint(runner.calls) != fmt.Sprint(want) {
		t.Fatalf("existing service argv=%q, want %q", runner.calls, want)
	}
	unit, err := os.ReadFile(unitPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(unit, []byte(`"--tls"`)) || !bytes.Contains(unit, []byte(`"100.64.0.2:8443"`)) {
		t.Fatalf("replacement unit bytes do not carry TLS/listen contract:\n%s", unit)
	}
}

func TestInstallUpSystemdWritesRestartPolicy(t *testing.T) {
	home := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "gateway%data")
	args := gatewayServiceArgs("/usr/bin/aru", []string{"[fe80::1%eth0]:8443"}, dataDir)
	if err := hostsvc.InstallGatewaySystemdUser(home, dataDir, args, &upInstallTestRunner{}); err != nil {
		t.Fatal(err)
	}
	unit, err := os.ReadFile(filepath.Join(home, ".config", "systemd", "user", gatewayServiceName))
	if err != nil {
		t.Fatal(err)
	}
	output := strings.ReplaceAll(filepath.Join(dataDir, "logs", "gateway.log"), "%", "%%")
	want := "[Unit]\nDescription=aru gateway\nStartLimitIntervalSec=0\n\n" +
		"[Service]\nExecStart=\"/usr/bin/aru\" \"gateway\" \"run\" \"--tls\" \"--listen\" \"[fe80::1%%eth0]:8443\" \"--data-dir\" \"" + strings.ReplaceAll(dataDir, "%", "%%") + "\"\n" +
		"Restart=on-failure\nRestartSec=5\nStandardOutput=append:" + output + "\nStandardError=append:" + output + "\n\n[Install]\nWantedBy=default.target\n"
	if string(unit) != want {
		t.Errorf("installed unit mismatch\ngot:\n%s\nwant:\n%s", unit, want)
	}
}

func TestGatewaySystemdUserUnitEscapesSpecifierAndRejectsWhitespaceLogPath(t *testing.T) {
	args := []string{"/usr/bin/aru", "gateway", "run", "--tls"}
	logPath := "/tmp/aru%logs/gateway.log"
	unit, err := hostsvc.GatewaySystemdUserUnit(args, logPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"StandardOutput", "StandardError"} {
		want := key + "=append:/tmp/aru%%logs/gateway.log\n"
		if !bytes.Contains(unit, []byte(want)) {
			t.Errorf("unit bytes missing unquoted percent-escaped output directive %q:\n%s", want, unit)
		}
	}
	if !bytes.Contains(unit, []byte(`ExecStart="/usr/bin/aru" "gateway" "run" "--tls"`)) {
		t.Fatalf("ExecStart argument quoting changed:\n%s", unit)
	}
	if _, err := hostsvc.GatewaySystemdUserUnit(args, "/tmp/aru log/gateway.log"); err == nil {
		t.Fatal("systemd output path with whitespace must fail fast")
	}
}

func systemdQuoteForTest(value string) string {
	return `"` + strings.ReplaceAll(value, "%", "%%") + `"`
}

func captureUpStderr(t *testing.T, fn func()) string {
	t.Helper()
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = write
	defer func() { os.Stderr = old }()
	fn()
	if err := write.Close(); err != nil {
		t.Fatal(err)
	}
	output, err := io.ReadAll(read)
	if err != nil {
		t.Fatal(err)
	}
	if err := read.Close(); err != nil {
		t.Fatal(err)
	}
	return string(output)
}
