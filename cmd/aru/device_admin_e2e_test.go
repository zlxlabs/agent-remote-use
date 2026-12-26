package main

import (
	"encoding/json"
	"os/exec"
	"strings"
	"syscall"
	"testing"
)

func TestE2EDeviceDisableAndEnable(t *testing.T) {
	t.Parallel()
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
	runCLIErr(t, "DEVICE_UNAVAILABLE", "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--resource", "echo",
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

func TestE2EStatusHolderVisibility(t *testing.T) {
	t.Parallel()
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

	agentA := tokenJSON(t, runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "alice",
		"--resources", "mac1:echo", "--gateway", gwURL, "--token", admin))
	agentB := tokenJSON(t, runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "bob",
		"--resources", "mac1:echo", "--gateway", gwURL, "--token", admin))
	leaseID := acquireLeaseID(t, gwURL, agentA.Token, "--device", "mac1", "--resource", "echo")

	adminRaw := runCLI(t, aruBin, "status", "--gateway", gwURL, "--token", admin)
	var adminMap map[string]any
	if err := json.Unmarshal(adminRaw, &adminMap); err != nil {
		t.Fatal(err)
	}
	row := e2eStatusResource(t, adminMap, "mac1", "echo")
	if row["state"] != "held" || row["lease_id"] != strings.SplitN(leaseID, ".", 2)[0] {
		t.Fatalf("admin status row=%v body=%s", row, adminRaw)
	}
	if _, ok := row["expires_at"]; !ok {
		t.Fatalf("admin missing expires_at: %s", adminRaw)
	}
	if row["holder_user"] != "alice" {
		t.Fatalf("holder_user=%v want alice", row["holder_user"])
	}
	if _, ok := row["holder_token_id"]; !ok {
		t.Fatalf("admin missing holder_token_id: %s", adminRaw)
	}

	agentRaw := runCLI(t, aruBin, "status", "--gateway", gwURL, "--token", agentB.Token)
	var agentMap map[string]any
	if err := json.Unmarshal(agentRaw, &agentMap); err != nil {
		t.Fatal(err)
	}
	rowB := e2eStatusResource(t, agentMap, "mac1", "echo")
	if rowB["lease_id"] != strings.SplitN(leaseID, ".", 2)[0] {
		t.Fatalf("agent lease_id=%v body=%s", rowB["lease_id"], agentRaw)
	}
	if _, ok := rowB["holder_user"]; ok {
		t.Fatalf("agent must omit holder_user, row=%v", rowB)
	}
	if _, ok := rowB["holder_token_id"]; ok {
		t.Fatalf("agent must omit holder_token_id, row=%v", rowB)
	}
}

func e2eStatusResource(t *testing.T, status map[string]any, device, resource string) map[string]any {
	t.Helper()
	devices, _ := status["devices"].([]any)
	for _, d := range devices {
		dm, _ := d.(map[string]any)
		if dm["name"] != device {
			continue
		}
		for _, r := range dm["resources"].([]any) {
			rm, _ := r.(map[string]any)
			if rm["resource"] == resource {
				return rm
			}
		}
	}
	t.Fatalf("resource %s/%s missing in %#v", device, resource, status)
	return nil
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
