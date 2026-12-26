package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestE2EHolderClearsRestartQuarantine 锁死真实节点重启触发的持有者自解除路径：
// 原持有者只能解除由自己的桌面+exec 租约触发的隔离，其他持有者的有效句柄被拒；
// 隔离解除后重新申请并经真实 exec 运行 echo 命令。改坏 restart 对账、status 归因、
// clear-quarantine 句柄/目标校验或节点清理回执，本测试都会失败。
func TestE2EHolderClearsRestartQuarantine(t *testing.T) {
	t.Parallel()
	gwDataDir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", gwDataDir)))
	gwURL := startGatewayProc(t, gwDataDir)
	nodeToken := mustDeviceToken(t, gwURL, admin, "mac1")
	otherNodeToken := mustDeviceToken(t, gwURL, admin, "mac2")
	holderToken := mustAgentToken(t, gwURL, admin, "u-holder", "mac1:desktop:agent-desktop,mac1:exec", "exec")
	otherToken := mustAgentToken(t, gwURL, admin, "u-other", "mac2:echo", "")
	stopOtherNode, _ := startNodeProc(t, gwURL, otherNodeToken, "mac2", t.TempDir())
	defer stopOtherNode()
	waitCLIStatus(t, gwURL, admin, "mac2", "online")

	nodeDir := t.TempDir()
	desktopBin := filepath.Join(nodeDir, "fake-desktop")
	fakeDesktop := `#!/bin/sh
case "$1" in
list-windows) printf '{"data":[{"id":"w1"}]}' ;;
screenshot) printf '{"ok":true}' ;;
*) exit 2 ;;
esac
`
	if err := os.WriteFile(desktopBin, []byte(fakeDesktop), 0o700); err != nil {
		t.Fatal(err)
	}
	startNode := func() (*exec.Cmd, func()) {
		cmd := exec.Command(aruBin, "node", "run", "--gateway", gwURL, "--token", nodeToken,
			"--device", "mac1", "--data-dir", nodeDir, "--desktop-bin", desktopBin,
			"--enable-echo", "--allow-exec")
		startAndWait(t, cmd, "connected boot_id=")
		return cmd, func() {
			if cmd.Process != nil {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
				_, _ = cmd.Process.Wait()
			}
		}
	}
	node, stopNode := startNode()
	defer func() { stopNode() }()
	waitCLIStatus(t, gwURL, admin, "mac1", "online")

	leaseRaw := runCLI(t, aruBin, "lease", "acquire", "--holder", "original-holder", "--device", "mac1",
		"--desktop", "--resource", "exec", "--gateway", gwURL, "--token", holderToken)
	var holderLease struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(leaseRaw, &holderLease); err != nil || holderLease.LeaseID == "" {
		t.Fatalf("decode original holder lease: err=%v output=%s", err, leaseRaw)
	}
	leaseID, _, ok := strings.Cut(holderLease.LeaseID, ".")
	if !ok || leaseID == "" {
		t.Fatalf("lease acquire did not return a handle: %s", leaseRaw)
	}

	if err := syscall.Kill(-node.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_, _ = node.Process.Wait()
	node, stopNode = startNode()
	waitCLIStatus(t, gwURL, admin, "mac1", "online")

	type resourceRow struct {
		Resource       string `json:"resource"`
		State          string `json:"state"`
		Reason         string `json:"reason"`
		CausedByLease  string `json:"caused_by_lease"`
		CausedByHolder string `json:"caused_by_holder"`
	}
	type deviceRow struct {
		Name      string        `json:"name"`
		Resources []resourceRow `json:"resources"`
	}
	type statusOutput struct {
		Devices []deviceRow `json:"devices"`
	}
	statusRows := func(raw []byte) (map[string]resourceRow, error) {
		var parsed statusOutput
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return nil, err
		}
		rows := make(map[string]resourceRow)
		for _, device := range parsed.Devices {
			if device.Name == "mac1" {
				for _, row := range device.Resources {
					rows[row.Resource] = row
				}
			}
		}
		return rows, nil
	}
	const desktop = "desktop:agent-desktop"
	const execResource = "exec"
	isRestartQuarantine := func(rows map[string]resourceRow) bool {
		row, found := rows[desktop]
		return found && row.State == "quarantined" && row.Reason == "restart" &&
			row.CausedByLease == leaseID && row.CausedByHolder == "original-holder"
	}
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	poll := time.NewTicker(50 * time.Millisecond)
	defer poll.Stop()
	for {
		statusRaw := runCLI(t, aruBin, "status", "--gateway", gwURL, "--token", admin)
		rows, err := statusRows(statusRaw)
		if err != nil {
			t.Fatalf("decode status after node restart: %v output=%s", err, statusRaw)
		}
		if isRestartQuarantine(rows) {
			break
		}
		select {
		case <-poll.C:
		case <-deadline.C:
			t.Fatalf("restart quarantine did not identify the original lease and holder; status=%s", statusRaw)
		}
	}

	// 另一 Agent 在 mac2 持有独立 echo 租约，拥有合法句柄但无权清理 mac1 上的隔离。
	otherRaw := runCLI(t, aruBin, "lease", "acquire", "--holder", "other-holder", "--device", "mac2",
		"--resource", "echo", "--gateway", gwURL, "--token", otherToken)
	var otherLease struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(otherRaw, &otherLease); err != nil || otherLease.LeaseID == "" {
		t.Fatalf("decode other holder lease: err=%v output=%s", err, otherRaw)
	}
	runCLIErr(t, "CONFLICT", "lease", "clear-quarantine", "--lease", otherLease.LeaseID,
		"--gateway", gwURL, "--token", otherToken)

	clearRaw := runCLI(t, aruBin, "lease", "clear-quarantine", "--lease", holderLease.LeaseID,
		"--gateway", gwURL, "--token", holderToken)
	if !strings.Contains(string(clearRaw), desktop) {
		t.Fatalf("holder clear response did not target the restart-quarantined desktop: %s", clearRaw)
	}
	deadline = time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	poll = time.NewTicker(50 * time.Millisecond)
	defer poll.Stop()
	for {
		statusRaw := runCLI(t, aruBin, "status", "--gateway", gwURL, "--token", admin)
		if statusResourceAvailable(statusRaw, "mac1", desktop) && statusResourceAvailable(statusRaw, "mac1", execResource) {
			break
		}
		select {
		case <-poll.C:
		case <-deadline.C:
			t.Fatalf("desktop and exec did not return to available after holder clear: %s", statusRaw)
		}
	}

	againRaw := runCLI(t, aruBin, "lease", "acquire", "--holder", "original-holder-again", "--device", "mac1",
		"--desktop", "--resource", "exec", "--gateway", gwURL, "--token", holderToken)
	var againLease struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(againRaw, &againLease); err != nil || againLease.LeaseID == "" || againLease.LeaseID == holderLease.LeaseID {
		t.Fatalf("desktop+exec could not be acquired again with a new handle: err=%v output=%s", err, againRaw)
	}
	callRaw := runCLI(t, aruBin, "exec", "--lease", againLease.LeaseID, "--gateway", gwURL, "--token", holderToken,
		"--", "sh", "-c", "printf 'holder-clear-restart-ok'")
	var call struct {
		Status string `json:"status"`
		Result struct {
			ExitCode int    `json:"exit_code"`
			Stdout   string `json:"stdout"`
		} `json:"result"`
	}
	if err := json.Unmarshal(callRaw, &call); err != nil || call.Status != "SUCCEEDED" ||
		call.Result.ExitCode != 0 || call.Result.Stdout != "holder-clear-restart-ok" {
		t.Fatalf("exec echo after holder clear failed: err=%v output=%s", err, callRaw)
	}
}
