package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/client"
	"github.com/zlxlabs/agent-remote-use/node"
)

func TestE2EJoinLeaveRejectsLeaseAndRejoinDoesNotRestoreOldGrant(t *testing.T) {
	gwURL, pin, admin, agentID, agentToken, pairingID, secret, _ := setupJoinGateway(t, "leave-e2e")
	oldAgentRaw := runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "old-agent",
		"--resources", "leave-e2e:echo", "--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	var oldAgent struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(oldAgentRaw, &oldAgent); err != nil || oldAgent.Token == "" {
		t.Fatalf("old agent token: %s err=%v", oldAgentRaw, err)
	}
	nodeDir := t.TempDir()
	invite := mustInvite(t, client.Invite{Addrs: []string{gwURL}, Pin: pin, PairingID: pairingID, Secret: secret})
	joinNodeForLeaveE2E(t, invite, nodeDir, "leave-e2e", pairingID, gwURL, pin, admin)
	configPath := filepath.Join(nodeDir, node.NodeConfigFilename)
	tokenPath := filepath.Join(nodeDir, node.NodeTokenFilename)
	keepPath := filepath.Join(nodeDir, "user.keep")
	if err := os.WriteFile(keepPath, []byte("retain"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := node.ReadNodeConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	nodeToken, err := node.ReadNodeToken(cfg)
	if err != nil {
		t.Fatal(err)
	}
	nd := exec.Command(aruBin, "node", "run", "--gateway", gwURL, "--gateway-pin", pin,
		"--token", nodeToken, "--device", "leave-e2e", "--data-dir", nodeDir, "--enable-echo")
	nodeOut := startLoggedCmd(t, nd, "connected boot_id=")
	defer func() {
		if nodeOut.isReaped() {
			return
		}
		if nd.Process != nil {
			_ = syscall.Kill(-nd.Process.Pid, syscall.SIGKILL)
		}
	}()
	waitStatusTLS(t, gwURL, admin, pin, "leave-e2e", "online")

	leaseRaw := runCLI(t, aruBin, "lease", "acquire", "--holder", "leave-holder", "--device", "leave-e2e", "--resource", "echo",
		"--gateway", gwURL, "--token", agentToken, "--gateway-pin", pin)
	var held struct {
		Lease string `json:"lease"`
	}
	if err := json.Unmarshal(leaseRaw, &held); err != nil || held.Lease == "" {
		t.Fatalf("lease acquire: %s err=%v", leaseRaw, err)
	}
	t.Setenv("HOME", t.TempDir())
	blocked, blockedErr := exec.Command(aruBin, "leave", "--config", configPath).CombinedOutput()
	if blockedErr == nil || !bytes.Contains(blocked, []byte("CONFLICT")) || !bytes.Contains(blocked, []byte("leave-holder")) {
		t.Fatalf("active lease leave err=%v output=%s", blockedErr, blocked)
	}
	for _, path := range []string{configPath, tokenPath} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("active lease removed local state %s: %v", path, err)
		}
	}
	runCLI(t, aruBin, "lease", "release", "--lease", held.Lease, "--gateway", gwURL, "--token", agentToken, "--gateway-pin", pin)
	leaveRaw := runCLI(t, aruBin, "leave", "--config", configPath)
	waited := make(chan error, 1)
	go func() { waited <- nd.Wait() }()
	select {
	case waitErr := <-waited:
		nodeOut.markReaped()
		out := nodeOut.flush()
		if waitErr == nil {
			t.Fatalf("original node process exited 0 after leave; want UNAUTHORIZED\n%s", out)
		}
		if !bytes.Contains([]byte(out), []byte("UNAUTHORIZED")) {
			t.Fatalf("original node process exited but error is not UNAUTHORIZED: waitErr=%v\n%s", waitErr, out)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("original node process still alive 10s after leave (pid=%d); timeout kill is not a pass\n%s", nd.Process.Pid, nodeOut.snapshot())
	}
	if !bytes.Contains(leaveRaw, []byte("leave-e2e")) || !bytes.Contains(leaveRaw, []byte(nodeDir)) {
		t.Fatalf("leave output=%s", leaveRaw)
	}
	for _, path := range []string{configPath, tokenPath} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("leave did not remove %s: %v", path, err)
		}
	}
	if raw, err := os.ReadFile(keepPath); err != nil || string(raw) != "retain" {
		t.Fatalf("leave removed unrelated data: raw=%q err=%v", raw, err)
	}
	unauthorized := runExpectFail(t, aruBin, "status", "--gateway", gwURL, "--token", nodeToken, "--gateway-pin", pin)
	if !bytes.Contains(unauthorized, []byte("UNAUTHORIZED")) {
		t.Fatalf("old node token still accepted: %s", unauthorized)
	}
	statusRaw := runCLI(t, aruBin, "status", "--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	var status struct {
		Devices []struct {
			Name string `json:"name"`
		} `json:"devices"`
	}
	if err := json.Unmarshal(statusRaw, &status); err != nil {
		t.Fatalf("status after leave: %s err=%v", statusRaw, err)
	}
	for _, device := range status.Devices {
		if device.Name == "leave-e2e" {
			t.Fatalf("removed device still appears in status: %s", statusRaw)
		}
	}

	// 同名设备重新配对并批准后，原来另一个 Agent 的 grant 不得复活。
	createdRaw := runCLI(t, aruBin, "admin", "pairing", "create", "--grant-token-id", agentID,
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	var created struct {
		PairingID string `json:"pairing_id"`
		Secret    string `json:"secret"`
	}
	if err := json.Unmarshal(createdRaw, &created); err != nil || created.PairingID == "" || created.Secret == "" {
		t.Fatalf("second pairing create: %s err=%v", createdRaw, err)
	}
	invite = mustInvite(t, client.Invite{Addrs: []string{gwURL}, Pin: pin, PairingID: created.PairingID, Secret: created.Secret})
	joinNodeForLeaveE2E(t, invite, nodeDir, "leave-e2e", created.PairingID, gwURL, pin, admin)
	cfg, err = node.ReadNodeConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	newNode, err := node.ReadNodeToken(cfg)
	if err != nil || newNode == nodeToken {
		t.Fatalf("rejoin token=%q old=%q err=%v", newNode, nodeToken, err)
	}
	ndRejoin := exec.Command(aruBin, "node", "run", "--gateway", gwURL, "--gateway-pin", pin,
		"--token", newNode, "--device", "leave-e2e", "--data-dir", nodeDir, "--enable-echo")
	startAndWait(t, ndRejoin, "connected boot_id=")
	defer killProc(t, ndRejoin)
	waitStatusTLS(t, gwURL, admin, pin, "leave-e2e", "online")
	oldGrant := runExpectFail(t, aruBin, "lease", "acquire", "--holder", "old-agent", "--device", "leave-e2e", "--resource", "echo",
		"--gateway", gwURL, "--token", oldAgent.Token, "--gateway-pin", pin)
	if !bytes.Contains(oldGrant, []byte("UNAUTHORIZED")) {
		t.Fatalf("old agent authorization revived after rejoin: %s", oldGrant)
	}
}

type loggedCmd struct {
	w       *io.PipeWriter
	scanned chan struct{}
	mu      sync.Mutex
	buf     bytes.Buffer
	reaped  bool
}

func (l *loggedCmd) markReaped() {
	l.mu.Lock()
	l.reaped = true
	l.mu.Unlock()
}

func (l *loggedCmd) isReaped() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.reaped
}

func (l *loggedCmd) snapshot() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func (l *loggedCmd) flush() string {
	_ = l.w.Close()
	select {
	case <-l.scanned:
	case <-time.After(time.Second):
	}
	return l.snapshot()
}

// startLoggedCmd 启动节点并等到上线日志，同时保留完整输出。断言完成前
// 不杀进程；超时仍存活必须是失败，不能把清理杀掉当成退出。
func startLoggedCmd(t *testing.T, cmd *exec.Cmd, needle string) *loggedCmd {
	t.Helper()
	r, w := io.Pipe()
	cmd.Stdout = w
	cmd.Stderr = w
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	out := &loggedCmd{w: w, scanned: make(chan struct{})}
	found := make(chan struct{}, 1)
	go func() {
		defer close(out.scanned)
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			line := sc.Text()
			out.mu.Lock()
			out.buf.WriteString(line + "\n")
			out.mu.Unlock()
			if strings.Contains(line, needle) {
				select {
				case found <- struct{}{}:
				default:
				}
			}
		}
	}()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = w.Close()
		if out.isReaped() || cmd.Process == nil {
			return
		}
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	})
	select {
	case <-found:
		return out
	case <-time.After(15 * time.Second):
		t.Fatalf("timeout waiting for %q\n%s", needle, out.snapshot())
		return out
	}
}

func joinNodeForLeaveE2E(t *testing.T, invite, nodeDir, device, pairingID, gwURL, pin, admin string) {
	t.Helper()
	jp := startJoin(t, invite, "--data-dir", nodeDir, "--device-name", device, "--no-service")
	jp.waitLine(t, "等待控制端批准", 30*time.Second)
	runCLI(t, aruBin, "admin", "pairing", "approve", "--pairing-id", pairingID, "--resources", "echo",
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	jp.waitLine(t, "aru node run --config ", 30*time.Second)
	if err := jp.waitExit(t, 15*time.Second); err != nil {
		t.Fatalf("join exit: %v\n%s", err, jp.output())
	}
}

func TestE2ELeaveAfterAdminRemovalCompletesLocalUninstall(t *testing.T) {
	gwURL, pin, admin, _, _, _, _, _ := setupJoinGateway(t, "leave-admin-removed")
	deviceRaw := runCLI(t, aruBin, "admin", "device", "add", "--name", "leave-admin-removed",
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	var device struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(deviceRaw, &device); err != nil || device.Token == "" {
		t.Fatalf("device token: %s err=%v", deviceRaw, err)
	}
	dir := t.TempDir()
	configPath := filepath.Join(dir, node.NodeConfigFilename)
	tokenPath := filepath.Join(dir, node.NodeTokenFilename)
	preserved := filepath.Join(dir, "ego.json")
	if err := node.WriteNodeConfig(dir, node.NodeConfigFile{
		Gateway: gwURL, GatewayPin: pin, Device: "leave-admin-removed",
	}, device.Token); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(preserved, []byte(`{"profiles":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir())
	runCLI(t, aruBin, "admin", "device", "remove", "--name", "leave-admin-removed",
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	out := runCLI(t, aruBin, "leave", "--config", configPath)
	if !bytes.Contains(out, []byte("控制端已吊销该节点令牌，继续本地卸载")) {
		t.Fatalf("missing continuation notice after admin removal: %s", out)
	}
	for _, path := range []string{configPath, tokenPath} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("leave after admin removal kept %s: %v", path, err)
		}
	}
	if _, err := os.Stat(preserved); err != nil {
		t.Fatalf("leave after admin removal deleted unrelated data: %v", err)
	}
}

func TestE2ELeaveUnavailableGatewayAndAdminCompensation(t *testing.T) {
	gwURL, pin, admin, _, _, _, _, _ := setupJoinGateway(t, "leave-offline")
	devRaw := runCLI(t, aruBin, "admin", "device", "add", "--name", "leave-offline", "--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	var device struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(devRaw, &device); err != nil || device.Token == "" {
		t.Fatalf("device token: %s err=%v", devRaw, err)
	}
	dir := t.TempDir()
	configPath := filepath.Join(dir, node.NodeConfigFilename)
	if err := node.WriteNodeConfig(dir, node.NodeConfigFile{
		Gateway: "https://127.0.0.1:1", GatewayPin: pin, Device: "leave-offline",
	}, device.Token); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir())
	out, err := exec.Command(aruBin, "leave", "--config", configPath).CombinedOutput()
	if err == nil || !bytes.Contains(out, []byte("本地已移除，控制端仍待吊销")) ||
		!bytes.Contains(out, []byte("aru admin device remove --name leave-offline")) {
		t.Fatalf("unreachable leave err=%v output=%s", err, out)
	}
	for _, path := range []string{configPath, filepath.Join(dir, node.NodeTokenFilename)} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("unreachable leave kept %s: %v", path, err)
		}
	}
	adminRemove := runCLI(t, aruBin, "admin", "device", "remove", "--name", "leave-offline", "--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	if !strings.Contains(string(adminRemove), "leave-offline") {
		t.Fatalf("admin compensation output=%s", adminRemove)
	}
	status := runCLI(t, aruBin, "status", "--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	if strings.Contains(string(status), "leave-offline") {
		t.Fatalf("compensated device remains visible: %s", status)
	}
}
