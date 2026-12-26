package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/client"
)

// TestE2EOnboardingUpPairJoinNodeRunEcho exercises the user path using only aru
// subprocesses at every command boundary. The pair command itself runs under a
// PTY; join receives its exact invitation through stdin, and the printed node
// command is parsed and executed without reconstructing its arguments.
func TestE2EOnboardingUpPairJoinNodeRunEcho(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("script"); err != nil {
		t.Skip("script utility is required to exercise interactive pair approval")
	}
	ip := firstPrivateIPv4(t)
	port := reserveTCPPort(t, ip)
	controlHome, deviceHome := t.TempDir(), t.TempDir()
	controlConfigHome, deviceConfigHome := t.TempDir(), t.TempDir()
	controlData := filepath.Join(controlHome, "gateway")
	deviceData := filepath.Join(deviceHome, "node")
	path := os.Getenv("PATH")
	controlEnv := []string{"HOME=" + controlHome, "XDG_CONFIG_HOME=" + controlConfigHome, "PATH=" + path,
		"ARU_UP_CANDIDATE_IPS=" + ip.String()}
	deviceEnv := []string{"HOME=" + deviceHome, "XDG_CONFIG_HOME=" + deviceConfigHome, "PATH=" + path}
	agentEnv := []string{"HOME=" + controlHome, "XDG_CONFIG_HOME=" + controlConfigHome, "PATH=" + path}

	upCtx, upCancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(upCancel)
	upCmd := exec.CommandContext(upCtx, aruBin, "up", "--run", "--data-dir", controlData, "--port", fmt.Sprint(port))
	upCmd.Env = controlEnv
	upCmd.Stdin = strings.NewReader("")
	up := startOnboardingProcess(t, upCmd)
	if line := up.waitLine(t, "listening on ", 30*time.Second); !strings.Contains(line, netip.AddrPortFrom(ip, uint16(port)).String()) {
		t.Fatalf("up --run did not listen on selected private address: %s", line)
	}
	configPath := filepath.Join(controlConfigHome, "aru", "config.json")
	configBytes, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	var config controlConfigFile
	if err := json.Unmarshal(configBytes, &config); err != nil || config.Gateway == "" || config.GatewayPin == "" || config.TokenFile == "" {
		t.Fatalf("up config=%s err=%v", configBytes, err)
	}
	agentTokenBytes, err := os.ReadFile(config.TokenFile)
	if err != nil {
		t.Fatal(err)
	}
	agentToken := strings.TrimSpace(string(agentTokenBytes))
	if agentToken == "" || strings.Contains(string(configBytes), agentToken) {
		t.Fatalf("up config must reference, not contain, the agent token: %s", configBytes)
	}

	pairCtx, pairCancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(pairCancel)
	pairCmd := exec.CommandContext(pairCtx, "script", "-q", "-e", "-f", "-c",
		shellQuote(aruBin)+" pair --data-dir "+shellQuote(controlData), "/dev/null")
	pairCmd.Env = controlEnv
	pair := startOnboardingProcess(t, pairCmd)
	inviteLine := pair.waitLine(t, "aru1:", 20*time.Second)
	inviteLine = onboardingInviteLine(inviteLine)
	client.InviteRelease = version
	invite, err := client.DecodeInvite(inviteLine)
	if err != nil {
		t.Fatalf("pair printed invalid invitation: %v; output=%q", err, pair.stdout())
	}
	if invite.Addrs == nil || invite.Pin != config.GatewayPin || invite.Secret == "" {
		t.Fatalf("pair invitation does not match up config: %+v", invite)
	}

	joinCtx, joinCancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(joinCancel)
	joinCmd := exec.CommandContext(joinCtx, aruBin, "join", "--no-service", "--data-dir", deviceData, "--device-name", "onboarding-e2e-device")
	joinCmd.Env = deviceEnv
	joinCmd.Stdin = strings.NewReader(inviteLine + "\n")
	join := startOnboardingProcess(t, joinCmd)
	join.waitLine(t, "等待控制端批准", 30*time.Second)
	pair.waitLine(t, "批准请求的非 exec 资源", 30*time.Second)
	if _, err := pair.stdinWrite([]byte("y\n")); err != nil {
		t.Fatalf("send PTY approval: %v", err)
	}
	if err := join.waitDone(30 * time.Second); err != nil {
		t.Fatalf("join exited: %v\n%s", err, join.output())
	}
	joinOutput := join.output()
	command := ""
	for _, line := range strings.Split(joinOutput, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "aru node run --config ") {
			command = strings.TrimSpace(line)
		}
	}
	if command == "" {
		t.Fatalf("join did not print node run command: %s", joinOutput)
	}
	fields := strings.Fields(command)
	if len(fields) != 5 || strings.Join(fields[:4], " ") != "aru node run --config" {
		t.Fatalf("unexpected printed command syntax %q", command)
	}
	printedConfig := fields[4]
	if printedConfig != filepath.Join(deviceData, "node.json") {
		t.Fatalf("join printed config path %q, expected its actual output file %q", printedConfig, filepath.Join(deviceData, "node.json"))
	}
	configOnDisk, err := os.ReadFile(printedConfig)
	if err != nil {
		t.Fatal(err)
	}
	var nodeConfig struct {
		Gateway   string   `json:"gateway"`
		Pin       string   `json:"gateway_pin"`
		Device    string   `json:"device"`
		TokenFile string   `json:"token_file"`
		Resources []string `json:"resources"`
	}
	if err := json.Unmarshal(configOnDisk, &nodeConfig); err != nil || nodeConfig.Gateway != config.Gateway || nodeConfig.Pin != config.GatewayPin ||
		nodeConfig.Device != "onboarding-e2e-device" || len(nodeConfig.Resources) != 1 || nodeConfig.Resources[0] != "echo" {
		t.Fatalf("join node.json=%s err=%v", configOnDisk, err)
	}
	nodeTokenBytes, err := os.ReadFile(nodeConfig.TokenFile)
	if err != nil {
		t.Fatal(err)
	}
	nodeToken := strings.TrimSpace(string(nodeTokenBytes))
	if nodeToken == "" {
		t.Fatal("join wrote an empty node token")
	}

	// Only replace the executable name with TestMain's aruBin; execute every
	// argument (including --config and its path) exactly as join printed it.
	nodeCtx, nodeCancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(nodeCancel)
	nodeArgs := append([]string(nil), fields[1:]...)
	nodeArgs = append(nodeArgs, "--token", nodeToken)
	nodeCmd := exec.CommandContext(nodeCtx, aruBin, nodeArgs...)
	nodeCmd.Env = deviceEnv
	node := startOnboardingProcess(t, nodeCmd)
	node.waitLine(t, "connected boot_id=", 30*time.Second)
	if err := pair.waitDone(20 * time.Second); err != nil {
		t.Fatalf("pair exited: %v\n%s", err, pair.output())
	}
	pairOutput := pair.output()
	approvedAt := strings.Index(pairOutput, "已批准设备 onboarding-e2e-device。")
	connectedAt := strings.Index(pairOutput, "节点已连接：onboarding-e2e-device")
	nextAt := strings.Index(pairOutput, "下一步：aru doctor --device onboarding-e2e-device --test")
	if approvedAt < 0 || connectedAt <= approvedAt || nextAt <= connectedAt {
		t.Fatalf("pair output must report approval, connection and next step in order:\n%s", pairOutput)
	}

	pairings := runOnboardingCommand(t, controlEnv, "admin", "pairing", "list", "--gateway", config.Gateway,
		"--gateway-pin", config.GatewayPin, "--token", strings.TrimSpace(readOnboardingFile(t, filepath.Join(controlData, "admin.token"))))
	if strings.Contains(pairings, invite.PairingID) {
		t.Fatalf("consumed pairing remains listed: %s", pairings)
	}

	leaseOut := runOnboardingCommand(t, agentEnv, "lease", "acquire", "--holder", "aru-test", "--device", nodeConfig.Device, "--resource", "echo")
	var lease struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal([]byte(leaseOut), &lease); err != nil || lease.LeaseID == "" {
		t.Fatalf("agent lease acquire=%s err=%v", leaseOut, err)
	}
	payload := `{"text":"m1-onboarding-echo"}`
	callOut := runOnboardingCommand(t, agentEnv, "call", "--lease", lease.LeaseID, "--resource", "echo", "--tool", "echo", "--params", payload)
	var call struct {
		Status string          `json:"status"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal([]byte(callOut), &call); err != nil || call.Status != "SUCCEEDED" {
		t.Fatalf("echo call failed: %s err=%v", callOut, err)
	}
	var echoResult struct {
		Tool   string          `json:"tool"`
		Params json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(call.Result, &echoResult); err != nil || echoResult.Tool != "echo" || !bytes.Equal(echoResult.Params, []byte(payload)) {
		t.Fatalf("echo result params do not exactly match request: result=%s err=%v", call.Result, err)
	}
	releaseOut := runOnboardingCommand(t, agentEnv, "lease", "release", "--lease", lease.LeaseID)

	// This same no-flag Agent operation must reach the gateway with the token
	// actually read via up's token_file; overwriting that file makes it unauthorized.
	if err := os.WriteFile(config.TokenFile, []byte("aru_agent_invalid_token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	badAgentOutput, badAgentErr := runOnboardingCommandResult(t, agentEnv, "lease", "acquire", "--holder", "aru-test", "--device", nodeConfig.Device, "--resource", "echo")
	if badAgentErr == nil || !strings.Contains(badAgentOutput, "UNAUTHORIZED") {
		t.Fatalf("same config-only Agent operation with replaced token_file must fail UNAUTHORIZED: err=%v output=%s", badAgentErr, badAgentOutput)
	}

	rejoinCtx, rejoinCancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(rejoinCancel)
	rejoinCmd := exec.CommandContext(rejoinCtx, aruBin, "join", "--data-dir", filepath.Join(t.TempDir(), "rejoin"), "--device-name", "onboarding-replay")
	rejoinCmd.Env = deviceEnv
	rejoinCmd.Stdin = strings.NewReader(inviteLine + "\n")
	rejoin := startOnboardingProcess(t, rejoinCmd)
	rejoinErr := rejoin.waitDone(20 * time.Second)
	if rejoinErr == nil || !strings.Contains(rejoin.output(), "PAIRING_REJECTED") {
		t.Fatalf("reusing consumed invitation must fail PAIRING_REJECTED: err=%v output=%s", rejoinErr, rejoin.output())
	}

	allOutput := strings.Join([]string{up.output(), pair.output(), joinOutput, node.output(), pairings, leaseOut, callOut, releaseOut, badAgentOutput, rejoin.output()}, "\n")
	for name, secret := range map[string]string{"invite secret": invite.Secret, "node token": nodeToken, "agent token": agentToken} {
		if secret != "" && strings.Contains(allOutput, secret) {
			t.Fatalf("a subprocess stdout/stderr leaked %s", name)
		}
	}

	// Context cleanup and process-group cleanup prevent `script`'s shell/aru
	// child and the foreground gateway/node from surviving the test.
}

type onboardingProcess struct {
	cmd       *exec.Cmd
	mu        sync.Mutex
	stdoutBuf bytes.Buffer
	stderrBuf bytes.Buffer
	done      chan struct{}
	err       error
	stdin     io.WriteCloser
}

func startOnboardingProcess(t *testing.T, cmd *exec.Cmd) *onboardingProcess {
	t.Helper()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	errOut, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stdin io.WriteCloser
	if cmd.Stdin == nil {
		stdin, err = cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
	}
	p := &onboardingProcess{cmd: cmd, done: make(chan struct{}), stdin: stdin}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var readers sync.WaitGroup
	readers.Add(2)
	go func() { defer readers.Done(); p.scanStdout(out) }()
	go func() { defer readers.Done(); p.copyStderr(errOut) }()
	go func() {
		// Read every pipe to EOF before Wait: Wait closes the pipes, and
		// closing them before the readers finish silently drops output
		// (#181: empty output after a non-zero exit).
		readers.Wait()
		p.err = cmd.Wait()
		close(p.done)
	}()
	t.Cleanup(func() {
		select {
		case <-p.done:
		default:
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		select {
		case <-p.done:
		case <-time.After(5 * time.Second):
		}
		if stdin != nil {
			_ = stdin.Close()
		}
	})
	return p
}

func (p *onboardingProcess) scanStdout(r io.Reader) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		p.mu.Lock()
		p.stdoutBuf.WriteString(scanner.Text() + "\n")
		p.mu.Unlock()
	}
}

func (p *onboardingProcess) copyStderr(r io.Reader) {
	chunk := make([]byte, 4096)
	for {
		n, err := r.Read(chunk)
		if n > 0 {
			p.mu.Lock()
			p.stderrBuf.Write(chunk[:n])
			p.mu.Unlock()
		}
		if err != nil {
			return
		}
	}
}

func (p *onboardingProcess) stdout() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stdoutBuf.String()
}

func (p *onboardingProcess) output() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stdoutBuf.String() + p.stderrBuf.String()
}

func (p *onboardingProcess) waitLine(t *testing.T, needle string, timeout time.Duration) string {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		out := p.output()
		for _, line := range strings.Split(out, "\n") {
			if strings.Contains(line, needle) {
				return strings.TrimSpace(line)
			}
		}
		select {
		case <-p.done:
			t.Fatalf("process exited before %q (err=%v):\n%s", needle, p.err, p.output())
		case <-timer.C:
			t.Fatalf("process did not print %q:\n%s", needle, p.output())
		case <-tick.C:
		}
	}
}

func (p *onboardingProcess) waitDone(timeout time.Duration) error {
	select {
	case <-p.done:
		return p.err
	case <-time.After(timeout):
		return fmt.Errorf("process did not exit within %s", timeout)
	}
}

func (p *onboardingProcess) stdinWrite(raw []byte) (int, error) { return p.stdin.Write(raw) }

func runOnboardingCommand(t *testing.T, env []string, args ...string) string {
	t.Helper()
	out, err := runOnboardingCommandResult(t, env, args...)
	if err != nil {
		t.Fatalf("aru %s failed: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

func runOnboardingCommandResult(t *testing.T, env []string, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	cmd := exec.CommandContext(ctx, aruBin, args...)
	cmd.Env = env
	p := startOnboardingProcess(t, cmd)
	err := p.waitDone(30 * time.Second)
	cancel()
	return p.output(), err
}

func onboardingInviteLine(line string) string {
	for _, field := range strings.Fields(line) {
		if strings.HasPrefix(field, "aru1:") {
			return field
		}
	}
	return strings.TrimSpace(line)
}

func readOnboardingFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}
