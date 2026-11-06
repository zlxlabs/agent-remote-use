package main

import (
	"os/exec"
	"strings"
	"testing"
)

func TestResolveNodeTokenPriority(t *testing.T) {
	cases := []struct {
		name      string
		flagToken string
		envToken  string
		want      string
	}{
		{name: "flag wins", flagToken: "flag-secret", envToken: "env-secret", want: "flag-secret"},
		{name: "environment fallback", envToken: "env-secret", want: "env-secret"},
		{name: "missing", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveNodeToken(tc.flagToken, tc.envToken); got != tc.want {
				t.Fatalf("resolved token = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestNodeRunUsesARUToken(t *testing.T) {
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", dir)
	gwURL := "http://" + startAndWait(t, gw, "listening on ")
	deviceName := "env-token-device"
	device := tokenJSON(t, runCLI(t, aruBin, "admin", "device", "add", "--name", deviceName, "--gateway", gwURL, "--token", admin))

	t.Setenv("ARU_TOKEN", device.Token)
	nodeDir := t.TempDir()
	nd := exec.Command(aruBin, "node", "run", "--gateway", gwURL, "--device", deviceName, "--data-dir", nodeDir, "--enable-echo")
	startAndWait(t, nd, "connected boot_id=")
	waitCLIStatus(t, gwURL, admin, deviceName, "online")
}

func TestRunNodeRequiresExplicitOrEnvironmentToken(t *testing.T) {
	t.Setenv("ARU_TOKEN", "")
	got := runNode([]string{"run", "--gateway", "http://127.0.0.1:1", "--device", "synthetic-device"})
	if got != 2 {
		t.Fatalf("exit code = %d, want 2 for missing token", got)
	}
}
