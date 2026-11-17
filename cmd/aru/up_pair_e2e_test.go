package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/client"
	"github.com/zlxlabs/agent-remote-use/gateway"
	"github.com/zlxlabs/agent-remote-use/internal/tlspin"
	"github.com/zlxlabs/agent-remote-use/proto"
	_ "modernc.org/sqlite"
)

func TestE2EGatewayRunRepeatedListen(t *testing.T) {
	dir := t.TempDir()
	first, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := first.Addr().(*net.TCPAddr).Port
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second, err := net.Listen("tcp", net.JoinHostPort("127.0.0.2", fmt.Sprint(port)))
	if err != nil {
		t.Skipf("loopback alias is unavailable: %v", err)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(aruBin, "gateway", "run", "--listen", net.JoinHostPort("127.0.0.1", fmt.Sprint(port)),
		"--listen", net.JoinHostPort("127.0.0.2", fmt.Sprint(port)), "--data-dir", dir)
	startAndWait(t, cmd, "listening on ")
	for _, host := range []string{"127.0.0.1", "127.0.0.2"} {
		endpoint := "http://" + net.JoinHostPort(host, fmt.Sprint(port)) + "/v1/status"
		deadline := time.Now().Add(5 * time.Second)
		for {
			request, err := http.NewRequest(http.MethodGet, endpoint, nil)
			if err != nil {
				t.Fatal(err)
			}
			response, err := (&http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 100 * time.Millisecond}).Do(request)
			if err == nil {
				response.Body.Close()
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("repeated --listen failed to serve %s: %v", host, err)
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
}

// U1：`aru up --run` 在进入前台网关之前打印与非前台模式相同的
// `aru mcp install` 提示行（README 推荐路径此前漏掉该提示）。行序断言锁
// 「打印于 gateway.Run 之前」。
func TestE2EUpRunPrintsMCPInstallHint(t *testing.T) {
	ip := firstPrivateIPv4(t)
	port := reserveTCPPort(t, ip)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("ARU_UP_CANDIDATE_IPS", ip.String())
	cmd := exec.Command(aruBin, "up", "--run", "--data-dir", filepath.Join(t.TempDir(), "gateway"), "--port", fmt.Sprint(port))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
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
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_, _ = cmd.Process.Wait()
		}
	})
	lines := make(chan string, 32)
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	// 提示行在 stdout（gateway.Run 的 listening 日志走 stderr，另路收集）。
	for {
		select {
		case line, ok := <-lines:
			if !ok {
				t.Fatalf("up --run stdout closed before printing the mcp install hint; stderr: %s", stderr.String())
			}
			if strings.Contains(line, "aru mcp install") {
				return
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("up --run did not print the mcp install hint within 20s; stderr: %s", stderr.String())
		}
	}
}

func TestCandidateIPv4Policy(t *testing.T) {
	for _, tc := range []struct {
		ip   string
		want bool
	}{
		{"10.0.0.4", true},
		{"172.31.1.2", true},
		{"192.168.1.5", true},
		{"100.64.0.1", true}, // Tailscale IPv4 address range.
		{"100.127.255.254", true},
		{"100.128.0.1", false}, // CGNAT beyond Tailscale's /10 is not a candidate.
		{"8.8.8.8", false},
		{"127.0.0.1", false},
		{"169.254.1.2", false},
		{"2001:db8::1", false},
	} {
		t.Run(tc.ip, func(t *testing.T) {
			ip, err := netip.ParseAddr(tc.ip)
			if err != nil {
				t.Fatal(err)
			}
			if got := allowedControlIPv4(ip); got != tc.want {
				t.Fatalf("allowedControlIPv4(%s)=%v, want %v", ip, got, tc.want)
			}
		})
	}
}

func TestE2EUpIdempotentAndPairNonTTY(t *testing.T) {
	ip := firstPrivateIPv4(t)
	port := reserveTCPPort(t, ip)
	dataDir := filepath.Join(t.TempDir(), "gateway")
	configHome := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv("ARU_UP_CANDIDATE_IPS", ip.String()+",203.0.113.17")
	baseEnv := cleanARUEnv(os.Environ())
	baseEnv = setEnv(baseEnv, "HOME", os.Getenv("HOME"))
	baseEnv = setEnv(baseEnv, "XDG_CONFIG_HOME", configHome)
	baseEnv = setEnv(baseEnv, "ARU_UP_CANDIDATE_IPS", os.Getenv("ARU_UP_CANDIDATE_IPS"))

	runARUWithEnv(t, baseEnv, "up", "--data-dir", dataDir, "--port", fmt.Sprint(port))
	listenPath := filepath.Join(dataDir, "listen.json")
	configPath := filepath.Join(configHome, "aru", "config.json")
	listenFirst, err := os.ReadFile(listenPath)
	if err != nil {
		t.Fatal(err)
	}
	configFirst, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	var config controlConfigFile
	if err := json.Unmarshal(configFirst, &config); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(configFirst), "aru_agent_") || config.Gateway == "" || config.GatewayPin == "" || config.TokenFile == "" {
		t.Fatalf("config must contain connection data and a token-file path only: %s", configFirst)
	}
	tokenBytes, err := os.ReadFile(config.TokenFile)
	if err != nil {
		t.Fatal(err)
	}
	tokenFirst := append([]byte(nil), tokenBytes...)
	agentToken := strings.TrimSpace(string(tokenBytes))
	if !strings.HasPrefix(agentToken, "aru_agent_") {
		t.Fatalf("token_file did not contain an agent token")
	}
	assertPrivateFile(t, configPath)
	assertPrivateFile(t, config.TokenFile)
	assertPrivateFile(t, filepath.Join(dataDir, "admin.token"))
	assertPrivateFile(t, listenPath)
	if strings.Contains(string(listenFirst), "203.0.113.17") || !strings.Contains(string(listenFirst), ip.String()) {
		t.Fatalf("listen.json must retain private candidate and exclude public candidate: %s", listenFirst)
	}
	pinFirst, err := gateway.TLSPin(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	agentCountFirst := countLocalAgentTokens(t, dataDir)
	if agentCountFirst != 1 {
		t.Fatalf("initial local agent token count=%d, want 1", agentCountFirst)
	}

	runARUWithEnv(t, baseEnv, "up", "--data-dir", dataDir, "--port", fmt.Sprint(port))
	listenSecond, err := os.ReadFile(listenPath)
	if err != nil {
		t.Fatal(err)
	}
	configSecond, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	tokenSecond, err := os.ReadFile(config.TokenFile)
	if err != nil {
		t.Fatal(err)
	}
	pinSecond, err := gateway.TLSPin(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(listenFirst, listenSecond) || !bytes.Equal(configFirst, configSecond) || !bytes.Equal(tokenFirst, tokenSecond) || pinFirst != pinSecond || countLocalAgentTokens(t, dataDir) != agentCountFirst {
		t.Fatalf("second up changed reconciled state: listen_equal=%v config_equal=%v pin_equal=%v token_file_equal=%v token_count=%d/%d",
			bytes.Equal(listenFirst, listenSecond), bytes.Equal(configFirst, configSecond), pinFirst == pinSecond,
			bytes.Equal(tokenFirst, tokenSecond), countLocalAgentTokens(t, dataDir), agentCountFirst)
	}

	gatewayProc := exec.Command(aruBin, "up", "--run", "--data-dir", dataDir, "--port", fmt.Sprint(port))
	gatewayProc.Env = baseEnv
	startedAddr := startAndWait(t, gatewayProc, "listening on ")
	wantListen := net.JoinHostPort(ip.String(), fmt.Sprint(port))
	if startedAddr != wantListen {
		t.Fatalf("up --run first listener=%q, want %q", startedAddr, wantListen)
	}
	if !strings.HasPrefix(config.Gateway, "https://") {
		t.Fatalf("up config gateway=%q, want HTTPS", config.Gateway)
	}

	if version != "dev" {
		t.Fatalf("aru test binary version=%q, want dev", version)
	}
	pairCmd := exec.Command(aruBin, "pair", "--data-dir", dataDir)
	pairCmd.Env = baseEnv
	pairCmd.Stdin = bytes.NewReader(nil) // subprocess stdin is a pipe, never a TTY.
	pairReader, err := pairCmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var pairErr bytes.Buffer
	pairCmd.Stderr = &pairErr
	pairCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := pairCmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if pairCmd.Process != nil {
			_ = syscall.Kill(-pairCmd.Process.Pid, syscall.SIGKILL)
			_, _ = pairCmd.Process.Wait()
		}
	})
	lines := make(chan string, 16)
	var pairOutput bytes.Buffer
	go func() {
		scanner := bufio.NewScanner(pairReader)
		for scanner.Scan() {
			line := scanner.Text()
			pairOutput.WriteString(line + "\n")
			lines <- line
		}
		close(lines)
	}()
	var inviteLine string
	select {
	case line, ok := <-lines:
		if !ok {
			t.Fatalf("pair exited without invite: %s", pairErr.String())
		}
		inviteLine = line
	case <-time.After(15 * time.Second):
		t.Fatal("pair did not print invitation")
	}
	if got := pairOutput.String(); got != inviteLine+"\n" {
		t.Fatalf("pair stdout before a device joins = %q, want exactly the invite line", got)
	}
	const devHint = "dev 构建，请按 README 安装同一版本\n"
	previousInviteRelease := client.InviteRelease
	t.Cleanup(func() { client.InviteRelease = previousInviteRelease })
	client.InviteRelease = version
	invite, err := client.DecodeInvite(inviteLine)
	if err != nil {
		t.Fatalf("pair output is not a valid invite: %v", err)
	}
	if invite.Release != "dev" {
		t.Fatalf("invite release=%q, want dev test-binary version", invite.Release)
	}

	sessionKey := "session-key-for-pair-e2e"
	nodeDir := filepath.Join(t.TempDir(), "node")
	joinCmd := exec.Command(aruBin, "join", "--no-service", "--data-dir", nodeDir, "--device-name", "pair-e2e-device")
	joinCmd.Env = baseEnv
	joinCmd.Stdin = strings.NewReader(inviteLine + "\n")
	joinReader, err := joinCmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var joinErr bytes.Buffer
	joinCmd.Stderr = &joinErr
	joinCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := joinCmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if joinCmd.Process != nil {
			_ = syscall.Kill(-joinCmd.Process.Pid, syscall.SIGKILL)
			_, _ = joinCmd.Process.Wait()
		}
	})
	joinLines := make(chan string, 16)
	var joinOutput bytes.Buffer
	go func() {
		scanner := bufio.NewScanner(joinReader)
		for scanner.Scan() {
			line := scanner.Text()
			joinOutput.WriteString(line + "\n")
			joinLines <- line
		}
		close(joinLines)
	}()
	waitPairOutput(t, joinLines, "兑换成功")
	for range lines {
	}
	if err := pairCmd.Wait(); err != nil {
		t.Fatalf("pair returned error: %v; stderr=%s; stdout=%s", err, pairErr.String(), pairOutput.String())
	}
	allPairOutput := pairOutput.String()
	if strings.Count(allPairOutput, "aru1:") != 1 || !strings.Contains(allPairOutput, "pair-e2e-device") || !strings.Contains(allPairOutput, "平台 "+runtime.GOOS) ||
		!strings.Contains(allPairOutput, "echo") || !strings.Contains(allPairOutput, "aru admin pairing approve") || strings.Contains(allPairOutput, agentToken) ||
		strings.Contains(allPairOutput, "releases/download/") {
		t.Fatalf("non-TTY pair must print invite once, pairing details and manual approval command without install hints: %s", allPairOutput)
	}
	if pairErr.String() != devHint {
		t.Fatalf("pair stderr changed after invitation redemption: %q, want %q", pairErr.String(), devHint)
	}

	adminTokenBytes, err := os.ReadFile(filepath.Join(dataDir, "admin.token"))
	if err != nil {
		t.Fatal(err)
	}
	adminToken := strings.TrimSpace(string(adminTokenBytes))
	if strings.Contains(allPairOutput, adminToken) {
		t.Fatal("pair stdout leaked the admin token")
	}
	runARUWithEnv(t, baseEnv, "admin", "pairing", "approve", "--pairing-id", invite.PairingID,
		"--resources", "echo", "--gateway", config.Gateway, "--gateway-pin", config.GatewayPin, "--token", adminToken)
	for range joinLines {
	}
	if err := joinCmd.Wait(); err != nil {
		t.Fatalf("aru join failed: %v; stderr=%s; stdout=%s", err, joinErr.String(), joinOutput.String())
	}
	if !strings.Contains(joinOutput.String(), "aru node run --config") {
		t.Fatalf("aru join did not finish in no-service mode: %s", joinOutput.String())
	}
	nodeTokenBytes, err := os.ReadFile(filepath.Join(nodeDir, "node.token"))
	if err != nil {
		t.Fatal(err)
	}
	nodeToken := strings.TrimSpace(string(nodeTokenBytes))
	if nodeToken == "" {
		t.Fatal("aru join wrote an empty node token")
	}

	nodeProc := exec.Command(aruBin, "node", "run", "--gateway", config.Gateway, "--gateway-pin", config.GatewayPin,
		"--token", nodeToken, "--device", "pair-e2e-device", "--enable-echo", "--data-dir", t.TempDir())
	nodeProc.Env = baseEnv
	startAndWait(t, nodeProc, "connected boot_id=")
	waitDeviceOnlineWithPin(t, config.Gateway, config.GatewayPin, adminToken)
	agentEnv := cleanARUEnv(baseEnv)
	leaseRaw := runARUWithEnv(t, agentEnv, "lease", "acquire", "--holder", "aru-test", "--device", "pair-e2e-device", "--resource", "echo")
	var lease struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(leaseRaw, &lease); err != nil || lease.LeaseID == "" {
		t.Fatalf("lease acquire via config.json: %v %s", err, leaseRaw)
	}
	callRaw := runARUWithEnv(t, agentEnv, "call", "--lease", lease.LeaseID, "--resource", "echo", "--tool", "echo", "--params", `{"text":"up-pair-e2e"}`)
	if !bytes.Contains(callRaw, []byte("up-pair-e2e")) {
		t.Fatalf("echo result does not contain payload: %s", callRaw)
	}
	if script, err := exec.LookPath("script"); err == nil {
		testPairTTYDecision(t, script, baseEnv, dataDir, config, sessionKey, "y", true)
		testPairTTYDecision(t, script, baseEnv, dataDir, config, sessionKey, "n", false)
	} else {
		t.Log("script utility unavailable; TTY approval path is not exercised in this environment")
	}
}

func testPairTTYDecision(t *testing.T, script string, env []string, dataDir string, config controlConfigFile, sessionKey, answer string, wantApproved bool) {
	t.Helper()
	cmdText := shellQuote(aruBin) + " pair --data-dir " + shellQuote(dataDir)
	cmd := exec.Command(script, "-q", "-e", "-f", "-c", cmdText, "/dev/null")
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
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
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_, _ = cmd.Process.Wait()
		}
	})
	lines := make(chan string, 32)
	var output bytes.Buffer
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			output.WriteString(line + "\n")
			lines <- line
		}
		close(lines)
	}()
	inviteLine := waitPairOutput(t, lines, "aru1:")
	client.InviteRelease = version
	invite, err := client.DecodeInvite(inviteLine)
	if err != nil {
		t.Fatalf("TTY pair invite decode: %v", err)
	}
	var joinCmd *exec.Cmd
	var joinLines chan string
	var joinErr bytes.Buffer
	var nodeDir string
	if wantApproved {
		nodeDir = filepath.Join(t.TempDir(), "node")
		joinCmd = exec.Command(aruBin, "join", "--no-service", "--data-dir", nodeDir, "--device-name", "pair-tty-device-y")
		joinCmd.Env = env
		joinCmd.Stdin = strings.NewReader(inviteLine + "\n")
		joinStdout, err := joinCmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		joinCmd.Stderr = &joinErr
		joinCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := joinCmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if joinCmd.Process != nil {
				_ = syscall.Kill(-joinCmd.Process.Pid, syscall.SIGKILL)
				_, _ = joinCmd.Process.Wait()
			}
		})
		joinLines = make(chan string, 16)
		go func() {
			scanner := bufio.NewScanner(joinStdout)
			for scanner.Scan() {
				joinLines <- scanner.Text()
			}
			close(joinLines)
		}()
		waitPairOutput(t, joinLines, "等待控制端批准")
	} else {
		postPinnedJSON(t, config.Gateway, config.GatewayPin, "/v1/pair/redeem", map[string]any{
			"pairing_id": invite.PairingID, "secret": invite.Secret, "session_key": sessionKey + "-tty-" + answer,
			"device_name": "pair-tty-device-" + answer, "platform": "test-tty", "offered_resources": []string{"echo"},
		})
	}
	waitPairOutput(t, lines, "批准请求的非 exec 资源")
	if _, err := stdin.Write([]byte(answer + "\n")); err != nil {
		t.Fatal(err)
	}
	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	if wantApproved {
		if err := joinCmd.Wait(); err != nil {
			t.Fatalf("aru join failed: %v; stderr=%s", err, joinErr.String())
		}
		nodeTokenBytes, err := os.ReadFile(filepath.Join(nodeDir, "node.token"))
		if err != nil {
			t.Fatal(err)
		}
		nodeCmd := exec.Command(aruBin, "node", "run", "--gateway", config.Gateway, "--gateway-pin", config.GatewayPin,
			"--token", strings.TrimSpace(string(nodeTokenBytes)), "--device", "pair-tty-device-y", "--enable-echo", "--data-dir", t.TempDir())
		nodeCmd.Env = env
		startAndWait(t, nodeCmd, "connected boot_id=")
		waitPairOutput(t, lines, "节点已连接：pair-tty-device-y")
	}
	for range lines {
	}
	processErr := cmd.Wait()
	if wantApproved {
		if processErr != nil {
			t.Fatalf("TTY pair process failed: %v; stderr=%s; stdout=%s", processErr, stderr.String(), output.String())
		}
		approved := strings.Index(output.String(), "已批准设备 pair-tty-device-y。")
		connected := strings.Index(output.String(), "节点已连接：pair-tty-device-y（资源 1 个）")
		next := strings.Index(output.String(), "下一步：aru doctor --device pair-tty-device-y --test")
		if !strings.Contains(output.String(), "可看屏幕、控制键鼠、使用该用户登录态") || !strings.Contains(output.String(), "目标 Agent") ||
			!strings.Contains(output.String(), "平台 "+runtime.GOOS) || !strings.Contains(output.String(), "echo") ||
			approved < 0 || connected <= approved || next <= connected {
			t.Fatalf("TTY confirmation did not show ordered approval, connection and next step: %s", output.String())
		}
		return
	}
	if processErr == nil || !strings.Contains(output.String(), proto.PAIRING_REJECTED) {
		t.Fatalf("TTY n response should expose PAIRING_REJECTED: err=%v stderr=%s stdout=%s", processErr, stderr.String(), output.String())
	}
	adminBytes, err := os.ReadFile(filepath.Join(dataDir, "admin.token"))
	if err != nil {
		t.Fatal(err)
	}
	api := &client.Client{Gateway: config.Gateway, Token: strings.TrimSpace(string(adminBytes)), Pin: config.GatewayPin}
	var rejected map[string]any
	err = api.Do("POST", "/v1/pair/collect", map[string]string{
		"pairing_id": invite.PairingID, "session_key": sessionKey + "-tty-n",
	}, &rejected)
	if !proto.Is(err, proto.PAIRING_REJECTED) {
		t.Fatalf("collect after TTY rejection error=%v, want PAIRING_REJECTED", err)
	}
}

func waitPairOutput(t *testing.T, lines <-chan string, substring string) string {
	t.Helper()
	timeout := time.NewTimer(15 * time.Second)
	defer timeout.Stop()
	for {
		select {
		case line, ok := <-lines:
			if !ok {
				t.Fatalf("pair output ended before %q", substring)
			}
			if strings.Contains(line, substring) {
				return line
			}
		case <-timeout.C:
			t.Fatalf("pair output did not include %q", substring)
		}
	}
}

func firstPrivateIPv4(t *testing.T) netip.Addr {
	t.Helper()
	interfaces, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	for _, iface := range interfaces {
		addrs, err := iface.Addrs()
		if err != nil {
			t.Fatal(err)
		}
		for _, addr := range addrs {
			prefix, err := netip.ParsePrefix(addr.String())
			if err == nil && prefix.Addr().Is4() && prefix.Addr().IsPrivate() {
				return prefix.Addr()
			}
		}
	}
	t.Skip("host has no RFC1918 or Tailscale IPv4 address for control listener")
	return netip.Addr{}
}

func reserveTCPPort(t *testing.T, ip netip.Addr) int {
	t.Helper()
	listener, err := net.Listen("tcp", net.JoinHostPort(ip.String(), "0"))
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	return port
}

func cleanARUEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, item := range env {
		if !strings.HasPrefix(item, "ARU_") {
			out = append(out, item)
		}
	}
	return out
}

func setEnv(env []string, key, value string) []string {
	out := make([]string, 0, len(env)+1)
	for _, item := range env {
		if !strings.HasPrefix(item, key+"=") {
			out = append(out, item)
		}
	}
	return append(out, key+"="+value)
}

func runARUWithEnv(t *testing.T, env []string, args ...string) []byte {
	t.Helper()
	cmd := exec.Command(aruBin, args...)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("aru %s failed: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

func assertPrivateFile(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("%s mode=%04o, want 0600", path, info.Mode().Perm())
	}
}

func countLocalAgentTokens(t *testing.T, dataDir string) int {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(dataDir, "aru.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var count int
	if err := db.QueryRow(`SELECT COUNT(1) FROM tokens WHERE kind = 'agent' AND revoked_at IS NULL`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func postPinnedJSON(t *testing.T, baseURL, pin, path string, input any, output ...any) {
	t.Helper()
	body, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	hc, err := tlspin.PinnedHTTPClient(baseURL, pin, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, baseURL+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		t.Fatalf("POST %s returned %d: %s", path, resp.StatusCode, responseBody)
	}
	if len(output) != 0 {
		if err := json.Unmarshal(responseBody, output[0]); err != nil {
			t.Fatalf("decode %s response: %v (%s)", path, err, responseBody)
		}
	}
}

func waitDeviceOnlineWithPin(t *testing.T, baseURL, pin, admin string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			t.Fatal("paired node did not become online")
		case <-tick.C:
			cmd := exec.Command(aruBin, "status", "--gateway", baseURL, "--gateway-pin", pin, "--token", admin)
			out, err := cmd.CombinedOutput()
			if err != nil {
				continue
			}
			var status struct {
				Devices []struct {
					Name   string `json:"name"`
					Status string `json:"status"`
				} `json:"devices"`
			}
			if json.Unmarshal(out, &status) != nil {
				continue
			}
			for _, device := range status.Devices {
				if device.Name == "pair-e2e-device" && device.Status == "online" {
					return
				}
			}
		}
	}
}
