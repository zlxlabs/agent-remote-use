package main

import (
	"encoding/json"
	"os/exec"
	"strings"
	"syscall"
	"testing"
)

func TestE2EDeviceDisableAndEnable(t *testing.T) {
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", dir)
	addr := startAndWait(t, gw, "listening on ")
	gwURL := "http://" + addr

	devOut := tokenJSON(t, runCLI(t, aruBin, "admin", "device", "add", "--name", "mac1", "--gateway", gwURL, "--token", admin))
	nodeDir := t.TempDir()
	node := exec.Command(aruBin, "node", "run", "--gateway", gwURL, "--token", devOut.Token,
		"--device", "mac1", "--data-dir", nodeDir, "--enable-echo")
	startAndWait(t, node, "connected boot_id=")
	waitCLIStatus(t, gwURL, admin, "mac1", "online")

	agent := tokenJSON(t, runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "disable-test",
		"--resources", "mac1:echo", "--gateway", gwURL, "--token", admin))
	leaseID := acquireLeaseID(t, gwURL, agent.Token, "--device", "mac1", "--resource", "echo")

	disabled := runCLI(t, aruBin, "admin", "device", "disable", "--name", "mac1", "--gateway", gwURL, "--token", admin)
	if !strings.Contains(string(disabled), `"status":"disabled"`) {
		t.Fatalf("disable response did not report disabled: %s", disabled)
	}
	waitCLIStatus(t, gwURL, admin, "mac1", "disabled")
	runCLIErr(t, "DEVICE_UNAVAILABLE", "lease", "acquire", "--device", "mac1", "--resource", "echo",
		"--gateway", gwURL, "--token", agent.Token)
	runCLIErr(t, "DEVICE_UNAVAILABLE", "call", "--lease", leaseID, "--resource", "echo", "--tool", "echo",
		"--params", `{}`, "--call-id", "disabled-call", "--gateway", gwURL, "--token", agent.Token)

	leaseRaw := runCLI(t, aruBin, "lease", "get", "--lease", leaseID, "--gateway", gwURL, "--token", agent.Token)
	var active struct {
		ReleasedAt     int64 `json:"released_at"`
		ReclaimPending bool  `json:"reclaim_pending"`
	}
	if err := json.Unmarshal(leaseRaw, &active); err != nil {
		t.Fatal(err)
	}
	if active.ReleasedAt != 0 || active.ReclaimPending {
		t.Fatalf("disable changed existing lease state: %s", leaseRaw)
	}

	enabled := runCLI(t, aruBin, "admin", "device", "enable", "--name", "mac1", "--gateway", gwURL, "--token", admin)
	if !strings.Contains(string(enabled), `"status":"online"`) {
		t.Fatalf("enable must restore reported online status: %s", enabled)
	}
	waitCLIStatus(t, gwURL, admin, "mac1", "online")
	runCLI(t, aruBin, "lease", "release", "--lease", leaseID, "--gateway", gwURL, "--token", agent.Token)

	runCLI(t, aruBin, "admin", "device", "disable", "--name", "mac1", "--gateway", gwURL, "--token", admin)
	stopE2EProcess(t, node)
	node = exec.Command(aruBin, "node", "run", "--gateway", gwURL, "--token", devOut.Token,
		"--device", "mac1", "--data-dir", nodeDir, "--enable-echo")
	startAndWait(t, node, "connected boot_id=")
	waitCLIStatus(t, gwURL, admin, "mac1", "disabled")

	stopE2EProcess(t, node)
	stopE2EProcess(t, gw)
	gw = exec.Command(aruBin, "gateway", "run", "--listen", addr, "--data-dir", dir)
	startAndWait(t, gw, "listening on ")
	node = exec.Command(aruBin, "node", "run", "--gateway", gwURL, "--token", devOut.Token,
		"--device", "mac1", "--data-dir", nodeDir, "--enable-echo")
	startAndWait(t, node, "connected boot_id=")
	waitCLIStatus(t, gwURL, admin, "mac1", "disabled")
	resumed := runCLI(t, aruBin, "admin", "device", "enable", "--name", "mac1", "--gateway", gwURL, "--token", admin)
	if !strings.Contains(string(resumed), `"status":"online"`) {
		t.Fatalf("enable after restart must restore current online report: %s", resumed)
	}

	runCLI(t, aruBin, "admin", "device", "disable", "--all", "--gateway", gwURL, "--token", admin)
	waitCLIStatus(t, gwURL, admin, "mac1", "disabled")
	runCLI(t, aruBin, "admin", "device", "enable", "--all", "--gateway", gwURL, "--token", admin)
	waitCLIStatus(t, gwURL, admin, "mac1", "online")
}

func stopE2EProcess(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if cmd.Process == nil {
		return
	}
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("process exited successfully after SIGTERM")
	}
	cmd.Process = nil
}
