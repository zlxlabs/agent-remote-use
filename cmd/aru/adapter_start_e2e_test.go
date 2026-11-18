package main

import (
	"database/sql"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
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
// healthy sibling use, and clean-boot recovery with the real aru processes.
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
	startNode := func() *exec.Cmd {
		cmd := exec.Command(aruBin, "node", "run", "--gateway", gwURL, "--token", deviceToken,
			"--device", "mac1", "--data-dir", nodeDir, "--enable-echo")
		startAndWait(t, cmd, "connected boot_id=")
		waitCLIStatus(t, gwURL, admin, "mac1", "online")
		return cmd
	}
	nodeProc := startNode()
	row, oldBoot := adapterStartStatusRow(t, gwURL, admin, decl.ResourceIOSSim)
	if row["state"] != "tool_unavailable" || row["reason"] != "agent-device version mismatch: want 0.21.37 got 0.21.36" {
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
	echoRaw := runCLI(t, aruBin, "call", "--lease", echoLease.LeaseID, "--resource", "echo", "--tool", "echo",
		"--params", `{"text":"healthy sibling"}`, "--call-id", "c_adapter_start_healthy",
		"--gateway", gwURL, "--token", agent)
	var echoResult struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(echoRaw, &echoResult); err != nil || echoResult.Status != "SUCCEEDED" {
		t.Fatalf("healthy echo call=%s err=%v", echoRaw, err)
	}

	db, err := sql.Open("sqlite", "file:"+filepath.Join(gwDir, "aru.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var initialUpdate int64
	if err := db.QueryRow(`SELECT updated_at FROM resource_states WHERE device = 'mac1' AND resource = ? AND state = 'tool_unavailable'`,
		decl.ResourceIOSSim).Scan(&initialUpdate); err != nil {
		t.Fatal(err)
	}
	deadline := time.NewTimer(8 * time.Second)
	tick := time.NewTicker(100 * time.Millisecond)
	defer deadline.Stop()
	defer tick.Stop()
	for {
		var updated int64
		err := db.QueryRow(`SELECT updated_at FROM resource_states WHERE device = 'mac1' AND resource = ? AND state = 'tool_unavailable'`,
			decl.ResourceIOSSim).Scan(&updated)
		if err != nil {
			t.Fatalf("startup failure row disappeared during status pushes: %v", err)
		}
		if updated > initialUpdate {
			break
		}
		select {
		case <-deadline.C:
			t.Fatal("node did not refresh failed-resource readiness within one status interval")
		case <-tick.C:
		}
	}
	row, _ = adapterStartStatusRow(t, gwURL, admin, decl.ResourceIOSSim)
	if row["state"] != "tool_unavailable" || row["reason"] != "agent-device version mismatch: want 0.21.37 got 0.21.36" {
		t.Fatalf("periodic status changed failed resource readiness: %v", row)
	}

	stopE2EProcess(t, nodeProc)
	agentdevicefake.WriteScenario(t, lk, []agentdevicefake.Step{{Dir: "00-version"}})
	if err := os.WriteFile(filepath.Join(lk.Dir, "step"), []byte("0"), 0o600); err != nil {
		t.Fatal(err)
	}
	startNode()
	row, newBoot := adapterStartStatusRow(t, gwURL, admin, decl.ResourceIOSSim)
	if newBoot == oldBoot {
		t.Fatalf("node restart reused boot id %q", newBoot)
	}
	if row["state"] != "available" {
		t.Fatalf("healthy new boot did not clear startup failure: %v", row)
	}
	caps = agentdevicefake.ReadCaptures(t, lk)
	if len(caps) != 2 || !reflect.DeepEqual(caps[1].Argv, []string{"--version"}) {
		t.Fatalf("restarted node fake argv=%+v, want successful version check", caps)
	}
}

// TestWebBridgeExternalBindBlocksLeaseButKeepsEchoOnline proves a real node's
// serialized startup readiness reaches the real gateway and blocks only the
// WebBridge resource while the device and sibling echo resource stay available.
func TestWebBridgeExternalBindBlocksLeaseButKeepsEchoOnline(t *testing.T) {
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
