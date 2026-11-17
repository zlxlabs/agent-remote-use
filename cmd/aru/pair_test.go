package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/client"
)

func TestE2EPairCommandReplacePersistsExplicitTarget(t *testing.T) {
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gwURL, pin, _ := startGatewayTLS(t, dir)
	_, agentToken := e2eAgent(t, gwURL, pin, admin)
	runCLI(t, aruBin, "admin", "device", "add", "--name", "replace-target",
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	if err := os.WriteFile(filepath.Join(dir, "agent.token"), []byte(agentToken), 0o600); err != nil {
		t.Fatal(err)
	}
	listen, err := json.Marshal(controlListenFile{Listen: []string{"127.0.0.1:8443"}, Addrs: []string{gwURL}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "listen.json"), listen, 0o600); err != nil {
		t.Fatal(err)
	}
	configRoot := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configRoot)
	if err := writeControlConfig(filepath.Join(configRoot, "aru", "config.json"), controlConfigFile{
		Gateway: gwURL, GatewayPin: pin, TokenFile: filepath.Join(dir, "agent.token"),
	}); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(aruBin, "pair", "--replace", "replace-target", "--data-dir", dir)
	cmd.Stdin = strings.NewReader("")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	stdoutReader := bufio.NewReader(stdout)
	line, err := stdoutReader.ReadString('\n')
	if err != nil {
		_ = cmd.Process.Kill()
		t.Fatal(err)
	}
	invite, err := client.DecodeInvite(strings.TrimSpace(line))
	if err != nil {
		_ = cmd.Process.Kill()
		t.Fatal(err)
	}
	_, status := pairPOSTPinned(t, gwURL, pin, "/v1/pair/redeem", map[string]any{
		"pairing_id": invite.PairingID, "secret": invite.Secret, "session_key": "pair-command-session",
		"device_name": "replace-target", "platform": "linux", "offered_resources": []string{"echo"},
	})
	if status != http.StatusOK {
		_ = cmd.Process.Kill()
		t.Fatalf("redeem status=%d", status)
	}
	remaining, err := io.ReadAll(stdoutReader)
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("aru pair: %v stderr=%s stdout=%s", err, stderr.String(), remaining)
	}
	var replaceTarget string
	db := e2ePairingDB(t, dir)
	if err := db.QueryRow(`SELECT replace_device FROM pairings WHERE id = ?`, invite.PairingID).Scan(&replaceTarget); err != nil || replaceTarget != "replace-target" {
		t.Fatalf("persisted replace_device=%q err=%v", replaceTarget, err)
	}
	if bytes.Contains(remaining, []byte("--resources")) {
		t.Fatalf("replacement manual approval must not grant resources: %s", remaining)
	}
}
