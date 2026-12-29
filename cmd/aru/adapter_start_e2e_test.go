package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/adapter/agentdevice/agentdevicefake"
	"github.com/zlxlabs/agent-remote-use/adapter/agentdevice/decl"
	_ "modernc.org/sqlite"
)

func adapterStartStatusRow(t *testing.T, gwURL, admin, resource string) (map[string]any, string) {
	t.Helper()
	raw := runCLI(t, aruBin, "status", "--gateway", gwURL, "--token", admin)
	var status struct {
		Devices []struct {
			BootID    string           `json:"boot_id"`
			Name      string           `json:"name"`
			Resources []map[string]any `json:"resources"`
		} `json:"devices"`
	}
	if err := json.Unmarshal(raw, &status); err != nil {
		t.Fatal(err, string(raw))
	}
	for _, device := range status.Devices {
		if device.Name != "mac1" {
			continue
		}
		for _, row := range device.Resources {
			if row["resource"] == resource {
				return row, device.BootID
			}
		}
	}
	t.Fatalf("status missing mac1/%s: %s", resource, raw)
	return nil, ""
}

// TestAdapterStartFailureKeepsHealthyResourceOnline proves the node-to-gateway
// hello handoff, immediate acquire gate, periodic readiness push, status reason,
// healthy sibling use, and recovery within the same node process.
func TestAdapterStartFailureKeepsHealthyResourceOnline(t *testing.T) {
	gwDir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", gwDir)))
	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", gwDir)
	gwURL := "http://" + startAndWait(t, gw, "listening on ")
	agent := mustAgentToken(t, gwURL, admin, "u1", "mac1:"+decl.ResourceIOSSim+",mac1:echo", "")
	deviceToken := mustDeviceToken(t, gwURL, admin, "mac1")

	nodeDir := t.TempDir()
	lk := agentdevicefake.Start(t, agentdevicefake.Opts{
		Dir: nodeDir, Recordings: agentdeviceRecordingsDir(t), Udid: agentdeviceFakeUdid,
		StateDir: filepath.Join(nodeDir, "state"),
		Steps:    []agentdevicefake.Step{{Dir: "00-version", Fault: "wrong-version"}},
	})
	config, err := json.Marshal(map[string]any{
		"bin": lk.Bin, "state_dir": lk.StateDir, "claims_dir": lk.ClaimsDir,
		"targets": []map[string]string{{"resource": decl.ResourceIOSSim, "platform": "ios", "udid": lk.Udid}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nodeDir, "agentdevice.json"), config, 0o600); err != nil {
		t.Fatal(err)
	}
	nodeProc := exec.Command(aruBin, "node", "run", "--gateway", gwURL, "--token", deviceToken,
		"--device", "mac1", "--data-dir", nodeDir, "--enable-echo")
	startAndWait(t, nodeProc, "connected boot_id=")
	waitCLIStatus(t, gwURL, admin, "mac1", "online")
	const failureReason = "agent-device version mismatch: want 0.21.37 got 0.21.36"
	row, oldBoot := adapterStartStatusRow(t, gwURL, admin, decl.ResourceIOSSim)
	if row["state"] != "tool_unavailable" || row["reason"] != failureReason {
		t.Fatalf("startup failure status row=%v; want tool_unavailable with version reason", row)
	}
	if oldBoot == "" {
		t.Fatal("status has no boot id")
	}
	caps := agentdevicefake.ReadCaptures(t, lk)
	if len(caps) != 1 || !reflect.DeepEqual(caps[0].Argv, []string{"--version"}) {
		t.Fatalf("fake upstream received argv=%+v, want the producer's --version invocation", caps)
	}

	runCLIErr(t, "DEVICE_UNAVAILABLE", "lease", "acquire", "--holder", "aru-test", "--device", "mac1",
		"--resource", decl.ResourceIOSSim, "--gateway", gwURL, "--token", agent)

	echoLeaseRaw := runCLI(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--resource", "echo",
		"--gateway", gwURL, "--token", agent)
	var echoLease struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(echoLeaseRaw, &echoLease); err != nil || echoLease.LeaseID == "" {
		t.Fatal(err, string(echoLeaseRaw))
	}
	assertEcho := func(callID string) {
		t.Helper()
		echoRaw := runCLI(t, aruBin, "call", "--lease", echoLease.LeaseID, "--resource", "echo", "--tool", "echo",
			"--params", `{"text":"healthy sibling"}`, "--call-id", callID,
			"--gateway", gwURL, "--token", agent)
		var echoResult struct {
			Status string `json:"status"`
		}
		if err := json.Unmarshal(echoRaw, &echoResult); err != nil || echoResult.Status != "SUCCEEDED" {
			t.Fatalf("healthy echo call=%s err=%v", echoRaw, err)
		}
	}
	assertEcho("c_adapter_start_healthy")

	db, err := sql.Open("sqlite", "file:"+filepath.Join(gwDir, "aru.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	readFaultUpdate := func() int64 {
		t.Helper()
		var boot, reason string
		var ready bool
		var updated int64
		err := db.QueryRow(`SELECT boot_id, ready, reason, updated_at FROM resource_readiness WHERE device = 'mac1' AND resource = ?`,
			decl.ResourceIOSSim).Scan(&boot, &ready, &reason, &updated)
		if err != nil || boot != oldBoot || ready || reason != failureReason {
			t.Fatalf("startup fault boot=%q ready=%t reason=%q updated_at=%d err=%v; want unready in boot %q", boot, ready, reason, updated, err, oldBoot)
		}
		return updated
	}
	initialUpdate := readFaultUpdate()
	deadline := time.NewTimer(8 * time.Second)
	tick := time.NewTicker(100 * time.Millisecond)
	defer deadline.Stop()
	defer tick.Stop()
	for {
		if readFaultUpdate() > initialUpdate {
			break
		}
		select {
		case <-deadline.C:
			t.Fatal("node did not refresh failed-resource readiness within one status interval")
		case <-tick.C:
		}
	}
	row, _ = adapterStartStatusRow(t, gwURL, admin, decl.ResourceIOSSim)
	if row["state"] != "tool_unavailable" || row["reason"] != failureReason {
		t.Fatalf("periodic status changed failed resource readiness: %v", row)
	}

	// Repair the upstream in place, preserving its invocation index and node process.
	steps := []agentdevicefake.Step{{Dir: "00-version", Fault: "wrong-version"}, {Dir: "00-version"}}
	agentdevicefake.WriteScenario(t, lk, steps)
	recovery := time.NewTimer(40 * time.Second) // 30s cooldown plus heartbeat interval and CI headroom.
	defer recovery.Stop()
	for {
		var boot string
		row, boot = adapterStartStatusRow(t, gwURL, admin, decl.ResourceIOSSim)
		if boot != oldBoot {
			t.Fatalf("repair changed node boot ID from %q to %q", oldBoot, boot)
		}
		if row["state"] == "available" {
			break
		}
		if row["state"] != "tool_unavailable" {
			t.Fatalf("unexpected status during in-place repair: %v", row)
		}
		select {
		case <-recovery.C:
			t.Fatalf("resource did not recover in the original node process: %v", row)
		case <-tick.C:
		}
	}
	assertEcho("c_adapter_start_recovered")
	leaseID := acquireAgentDeviceLeaseOn(t, gwURL, agent, decl.ResourceIOSSim)
	session := "aru-" + strings.SplitN(leaseID, ".", 2)[0]
	steps = append(steps, agentdevicefake.Step{Dir: "12-wait-1500", Map: mapSession("aru-probe-1", session)})
	agentdevicefake.WriteScenario(t, lk, steps)
	var result struct {
		Status string `json:"status"`
	}
	raw := agentdeviceCall(t, gwURL, agent, leaseID, "wait", "c_adapter_start_wait", `{"ms":1500}`)
	if err := json.Unmarshal(raw, &result); err != nil || result.Status != "SUCCEEDED" {
		t.Fatalf("call after repair=%s err=%v", raw, err)
	}
	caps = agentdevicefake.ReadCaptures(t, lk)
	wantWait := []string{"wait", "1500", "--session", session, "--udid", lk.Udid, "--json", "--daemon-transport", "socket", "--state-dir", lk.StateDir}
	if len(caps) != 3 || !reflect.DeepEqual(caps[1].Argv, []string{"--version"}) || !reflect.DeepEqual(caps[2].Argv, wantWait) {
		t.Fatalf("same-process fake argv=%+v, want exactly two version probes and one wait", caps)
	}
}

func TestCuaStartupReadinessAcrossBoots(t *testing.T) {
	t.Parallel()
	const resource = "desktop:cua"
	gwDir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", gwDir)))
	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", gwDir)
	gwURL := "http://" + startAndWait(t, gw, "listening on ")
	deviceToken := mustDeviceToken(t, gwURL, admin, "mac1")
	agent := mustAgentToken(t, gwURL, admin, "u1", "mac1:"+resource, "")

	nodeDir := t.TempDir()
	bin := filepath.Join(nodeDir, "cua-driver")
	script := `#!/bin/sh
cd "${0%/*}" || exit 1
printf '%s\0' "$@" >> argv
case "$*" in
  --version)
    if [ -f healthy ] || [ "$(uname -s)" = Darwin ]; then echo 'cua-driver 0.41.2';
    else echo 'cua-driver 0.41.1'; fi;;
  'permissions status')
    if [ -f healthy ]; then echo 'Accessibility:    ✅ granted';
    else echo 'No CuaDriver daemon is running'; fi;;
  *) exit 64;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg, err := json.Marshal(map[string]string{"bin": bin, "version": "0.41.2"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nodeDir, "cua.json"), cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	newNode := func() *exec.Cmd {
		return exec.Command(aruBin, "node", "run", "--gateway", gwURL, "--token", deviceToken,
			"--device", "mac1", "--data-dir", nodeDir)
	}
	probe := "--version\x00"
	reason := "cua-driver version mismatch: want 0.41.2"
	if runtime.GOOS == "darwin" {
		probe += "permissions\x00status\x00"
		reason = "cua-driver daemon not running upstream_code=daemon_not_running"
	}

	first := newNode()
	oldBoot := startAndWait(t, first, "connected boot_id=")
	row, boot := adapterStartStatusRow(t, gwURL, admin, resource)
	if oldBoot == "" || boot != oldBoot || row["state"] != "tool_unavailable" || row["reason"] != reason {
		t.Fatalf("first boot=%q status boot=%q row=%v", oldBoot, boot, row)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(gwDir, "aru.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var faultBoot, storedReason string
	var ready bool
	if err := db.QueryRow(`SELECT boot_id, ready, reason FROM resource_readiness WHERE device='mac1' AND resource=?`, resource).
		Scan(&faultBoot, &ready, &storedReason); err != nil || faultBoot != oldBoot || ready || storedReason != reason {
		t.Fatalf("old fault boot=%q ready=%t reason=%q err=%v; want unready in boot %q", faultBoot, ready, storedReason, err, oldBoot)
	}
	// Capture the gateway's committed hello state, before a fast status frame can
	// hide a transient available. Only hello writes boot_id, not device_status.
	if _, err := db.Exec(`CREATE TABLE cua_hello_snapshot(device_boot_id TEXT, fault_boot_id TEXT, ready INTEGER, reason TEXT);
		CREATE TRIGGER snapshot_cua_hello AFTER UPDATE OF boot_id ON devices BEGIN
			INSERT INTO cua_hello_snapshot SELECT NEW.boot_id, boot_id, ready, reason FROM resource_readiness
			WHERE device=NEW.name AND resource='desktop:cua';
		END;`); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(-first.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if _, err := first.Process.Wait(); err != nil {
		t.Fatal(err)
	}
	boot = startAndWait(t, newNode(), "connected boot_id=")
	if err := db.QueryRow(`SELECT fault_boot_id, ready, reason FROM cua_hello_snapshot WHERE device_boot_id=?`, boot).
		Scan(&faultBoot, &ready, &storedReason); err != nil || boot == "" || boot == oldBoot || faultBoot != boot || ready || storedReason != reason {
		t.Fatalf("restart hello old=%q new=%q fault_boot=%q ready=%t reason=%q err=%v", oldBoot, boot, faultBoot, ready, storedReason, err)
	}
	row, statusBoot := adapterStartStatusRow(t, gwURL, admin, resource)
	if statusBoot != boot || row["state"] != "tool_unavailable" || row["reason"] != reason {
		t.Fatalf("restart status boot=%q row=%v", statusBoot, row)
	}
	runCLIErr(t, "DEVICE_UNAVAILABLE", "lease", "acquire", "--holder", "aru-test", "--device", "mac1",
		"--resource", resource, "--gateway", gwURL, "--token", agent)

	if err := os.WriteFile(filepath.Join(nodeDir, "healthy"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, "desktop:cua ready in the restarted boot", func() bool {
		row, statusBoot := adapterStartStatusRow(t, gwURL, admin, resource)
		if statusBoot != boot || (row["state"] != "tool_unavailable" && row["state"] != "available") {
			t.Fatalf("repair status boot=%q row=%v", statusBoot, row)
		}
		return row["state"] == "available"
	})
	argvPath := filepath.Join(nodeDir, "argv")
	argv, err := os.ReadFile(argvPath)
	if err != nil || !bytes.Equal(argv, bytes.Repeat([]byte(probe), len(argv)/len(probe))) || len(argv) < 5*len(probe) {
		t.Fatalf("actual argv=%q err=%v; want at least start + hello per boot and a recovery probe", argv, err)
	}
	lastSeen := func() int64 {
		t.Helper()
		var ts int64
		if err := db.QueryRow(`SELECT last_seen FROM devices WHERE name='mac1' AND boot_id=?`, boot).Scan(&ts); err != nil {
			t.Fatal(err)
		}
		return ts
	}
	seen := lastSeen()
	// Prove at least one more status frame was processed by the same boot, not
	// merely that the fake CLI log was unchanged for some wall-clock duration.
	waitForCondition(t, "next status frame after recovery", func() bool { return lastSeen() > seen })
	if after, err := os.ReadFile(argvPath); err != nil || !bytes.Equal(after, argv) {
		t.Fatalf("healthy heartbeat invoked the CLI: before=%q after=%q err=%v", argv, after, err)
	}
	acquireResource(t, gwURL, agent, resource)
}

// TestWebBridgeExternalBindBlocksLeaseButKeepsEchoOnline proves a real node's
// serialized startup readiness reaches the real gateway and blocks only the
// WebBridge resource while the device and sibling echo resource stay available.
func TestWebBridgeExternalBindBlocksLeaseButKeepsEchoOnline(t *testing.T) {
	t.Parallel()
	gwDir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", gwDir)))
	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", gwDir)
	gwURL := "http://" + startAndWait(t, gw, "listening on ")
	const resource = "browser:webbridge:work"
	agent := mustAgentToken(t, gwURL, admin, "u1", "mac1:"+resource+",mac1:echo", "")
	deviceToken := mustDeviceToken(t, gwURL, admin, "mac1")

	nodeDir := t.TempDir()
	config, err := json.Marshal(map[string]any{"profiles": []map[string]any{{
		"name": "work", "port": 10086, "command": "/not/a/real-webbridge",
		"args": []string{"run", "--addr", "0.0.0.0:{port}"},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nodeDir, "webbridge.json"), config, 0o600); err != nil {
		t.Fatal(err)
	}
	nodeProc := exec.Command(aruBin, "node", "run", "--gateway", gwURL, "--token", deviceToken,
		"--device", "mac1", "--data-dir", nodeDir, "--enable-echo")
	startAndWait(t, nodeProc, "connected boot_id=")
	waitCLIStatus(t, gwURL, admin, "mac1", "online")

	row, _ := adapterStartStatusRow(t, gwURL, admin, resource)
	reason, _ := row["reason"].(string)
	if row["state"] != "tool_unavailable" || !strings.Contains(reason, "upstream_bind_off_loopback") {
		t.Fatalf("gateway resource row=%v; want tool_unavailable with external-bind reason", row)
	}
	if strings.Contains(reason, "0.0.0.0") {
		t.Fatalf("gateway reason leaked full bind address: %v", reason)
	}
	runCLIErr(t, "DEVICE_UNAVAILABLE", "lease", "acquire", "--holder", "aru-test", "--device", "mac1",
		"--resource", resource, "--gateway", gwURL, "--token", agent)

	echoLeaseRaw := runCLI(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--resource", "echo",
		"--gateway", gwURL, "--token", agent)
	var echoLease struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(echoLeaseRaw, &echoLease); err != nil || echoLease.LeaseID == "" {
		t.Fatalf("decode echo lease %s: %v", echoLeaseRaw, err)
	}
	echoRaw := runCLI(t, aruBin, "call", "--lease", echoLease.LeaseID, "--resource", "echo", "--tool", "echo",
		"--params", `{"text":"healthy sibling"}`, "--call-id", "c_webbridge_external_bind_echo",
		"--gateway", gwURL, "--token", agent)
	var echoResult struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(echoRaw, &echoResult); err != nil || echoResult.Status != "SUCCEEDED" {
		t.Fatalf("healthy echo call=%s err=%v", echoRaw, err)
	}
}
