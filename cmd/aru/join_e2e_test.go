package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/client"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func startJoin(t *testing.T, invite string, args ...string) *aruProcess {
	t.Helper()
	cmd := exec.Command(aruBin, append([]string{"join"}, args...)...)
	cmd.Stdin = strings.NewReader(invite + "\n")
	return startCapturedARU(t, cmd)
}

func TestStartJoinCleanupKillsWaitingProcess(t *testing.T) {
	t.Parallel()
	gwURL, pin, _, _, _, pairingID, secret, _ := setupJoinGateway(t, "join-cleanup-abort")
	invite := mustInvite(t, client.Invite{Addrs: []string{gwURL}, Pin: pin, PairingID: pairingID, Secret: secret})
	var jp *aruProcess
	var pid int
	if !t.Run("cleanup while waiting", func(t *testing.T) {
		jp = startJoin(t, invite, "--data-dir", t.TempDir(), "--device-name", "join-cleanup-abort", "--no-service")
		pid = jp.cmd.Process.Pid
		jp.waitLine(t, "等待控制端批准", 30*time.Second)
	}) {
		return
	}
	select {
	case <-jp.exited:
	default:
		t.Fatal("join cleanup returned before the sole cmd.Wait completed")
	}
	if jp.exitErr == nil {
		t.Fatal("join waiting for approval exited without a kill")
	}
	if !strings.Contains(jp.output(), "等待控制端批准") {
		t.Fatalf("join output was not retained after cleanup:\n%s", jp.output())
	}
	if _, err := os.Stat("/proc/self"); err == nil {
		if _, err := os.Stat(fmt.Sprintf("/proc/%d", pid)); !os.IsNotExist(err) {
			t.Fatalf("join process %d still exists after cleanup: %v", pid, err)
		}
	}
}

// waitGatewayLog 等待另一个进程写出的网关日志被捕获；timeout 内未见目标时
// 带上最后一次读取的完整缓冲，调用方仍须单独断言目标计数的精确语义。
func waitGatewayLog(t *testing.T, logs func() string, needle string, timeout time.Duration) string {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	last := logs()
	for {
		if strings.Contains(last, needle) {
			return last
		}
		select {
		case <-ticker.C:
			last = logs()
		case <-timer.C:
			last = logs()
			if strings.Contains(last, needle) {
				return last
			}
			t.Fatalf("gateway log missing %q within %s; last logs:\n%s", needle, timeout, last)
		}
	}
}

func runJoinExpectFail(t *testing.T, stdin string, args ...string) []byte {
	t.Helper()
	cmd := exec.Command(aruBin, append([]string{"join"}, args...)...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected join to fail, got success: %s", out)
	}
	return out
}

// setupJoinGateway 建网关、agent 令牌与 open 状态的配对，返回组成邀请串
// 所需的字段与网关日志句柄。
func setupJoinGateway(t *testing.T, device string) (gwURL, pin, admin, agentID, agentToken, pairingID, secret string, logs func() string) {
	t.Helper()
	dir := t.TempDir()
	admin = strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gwURL, pin, proc := startGatewayTLS(t, dir)
	logs = proc.output
	agentID, agentToken = e2eAgent(t, gwURL, pin, admin)
	createdRaw := runCLI(t, aruBin, "admin", "pairing", "create", "--grant-token-id", agentID,
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	var created struct {
		PairingID string `json:"pairing_id"`
		Secret    string `json:"secret"`
	}
	if err := json.Unmarshal(createdRaw, &created); err != nil || created.PairingID == "" || created.Secret == "" {
		t.Fatalf("pairing create: %s err=%v", createdRaw, err)
	}
	return gwURL, pin, admin, agentID, agentToken, created.PairingID, created.Secret, logs
}

func mustInvite(t *testing.T, inv client.Invite) string {
	t.Helper()
	s, err := client.EncodeInvite(inv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func assertNoSecrets(t *testing.T, out string, secrets ...string) {
	t.Helper()
	for _, s := range secrets {
		if s != "" && strings.Contains(out, s) {
			t.Fatalf("output leaks a secret:\n%s", out)
		}
	}
}

// listedPairingState 从 admin list 取配对状态；open/failed/expired 的配对
// 不在列表里（契约 §2.2 只列 pending 与 approved），返回空串。「仍 open」的
// 断言 = 不在列表 + 网关日志零 redeem。
func listedPairingState(t *testing.T, gwURL, pin, admin, pairingID string) string {
	t.Helper()
	listRaw := runCLI(t, aruBin, "admin", "pairing", "list",
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	var listed struct {
		Pairings []struct {
			PairingID string `json:"pairing_id"`
			State     string `json:"state"`
		} `json:"pairings"`
	}
	if err := json.Unmarshal(listRaw, &listed); err != nil {
		t.Fatalf("list: %s err=%v", listRaw, err)
	}
	for _, p := range listed.Pairings {
		if p.PairingID == pairingID {
			return p.State
		}
	}
	return ""
}

// 行为验收 1：admin 建配对 → 契约 §3 邀请串 → aru join（stdin）→ 等待批准 →
// approve → node.json（0600）+ 打印 node run 命令 → 执行打印的命令原样上线 →
// grant 令牌对该新设备 echo 闭环；网关侧恰一次 redeem、恰一次签发 collect。
func TestE2EJoinHappyPathEcho(t *testing.T) {
	t.Parallel()
	gwURL, pin, admin, _, agentToken, pairingID, secret, logs := setupJoinGateway(t, "join-mac1")
	invite := mustInvite(t, client.Invite{Addrs: []string{gwURL}, Pin: pin, PairingID: pairingID, Secret: secret})
	nodeDir := t.TempDir()
	jp := startJoin(t, invite, "--data-dir", nodeDir, "--device-name", "join-mac1", "--no-service")
	jp.waitLine(t, "等待控制端批准", 30*time.Second)
	runCLI(t, aruBin, "admin", "pairing", "approve", "--pairing-id", pairingID, "--resources", "echo",
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	jp.waitLine(t, "aru node run --config ", 30*time.Second)
	if err := jp.waitExit(t, 15*time.Second); err != nil {
		t.Fatalf("join exit: %v\n%s", err, jp.output())
	}
	out := jp.output()

	// join 写出的 node.json 字节：字段与权限。
	cfgPath := filepath.Join(nodeDir, "node.json")
	fi, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("node.json perm = %v, want 0600", fi.Mode().Perm())
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Gateway    string   `json:"gateway"`
		GatewayPin string   `json:"gateway_pin"`
		Device     string   `json:"device"`
		TokenFile  string   `json:"token_file"`
		Resources  []string `json:"resources"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("node.json: %s err=%v", raw, err)
	}
	if cfg.Gateway != gwURL || cfg.GatewayPin != pin || cfg.Device != "join-mac1" ||
		fmt.Sprint(cfg.Resources) != "[echo]" {
		t.Fatalf("node.json = %s", raw)
	}
	tokenPath := filepath.Join(nodeDir, "node.token")
	if cfg.TokenFile != tokenPath {
		t.Fatalf("token_file = %q, want %q", cfg.TokenFile, tokenPath)
	}
	ti, err := os.Stat(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	if ti.Mode().Perm() != 0o600 {
		t.Fatalf("node.token perm = %v, want 0600", ti.Mode().Perm())
	}
	tokb, err := os.ReadFile(tokenPath)
	if err != nil || strings.TrimSpace(string(tokb)) == "" {
		t.Fatalf("node.token empty err=%v", err)
	}
	nodeToken := strings.TrimSpace(string(tokb))

	// 网关侧实际收到的请求：恰一次成功 redeem、恰一次签发 collect；
	// stdout/stderr 不出现邀请串秘密与节点令牌。
	// join 退出时 collect 行已写入网关 stdout，但拷贝进测试缓冲是异步
	// 的（#181 曾拿到残缺日志）：有界等待目标行被捕获，再断言两类事件恰各一次。
	gwLogs := waitGatewayLog(t, logs, "pairing collect pairing_id="+pairingID, 15*time.Second)
	if got := strings.Count(gwLogs, "pairing redeemed pairing_id="+pairingID); got != 1 {
		t.Fatalf("gateway redeem count = %d, want 1\n%s", got, gwLogs)
	}
	if got := strings.Count(gwLogs, "pairing collect pairing_id="+pairingID); got != 1 {
		t.Fatalf("gateway collect-issue count = %d, want 1\n%s", got, gwLogs)
	}
	assertNoSecrets(t, out, secret, nodeToken)

	// 执行 join 打印出的命令（不加任何额外标志），节点上线并 echo 闭环。
	lines := strings.Split(strings.TrimSpace(out), "\n")
	printed := lines[len(lines)-1]
	if !strings.HasPrefix(printed, "aru node run --config ") {
		t.Fatalf("last line = %q", printed)
	}
	printedCfg := strings.TrimPrefix(printed, "aru node run --config ")
	nd := exec.Command(aruBin, "node", "run", "--config", printedCfg)
	startAndWait(t, nd, "connected boot_id=")
	waitStatusTLS(t, gwURL, admin, pin, "join-mac1", "online")

	leaseRaw := runCLI(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "join-mac1", "--resource", "echo",
		"--gateway", gwURL, "--token", agentToken, "--gateway-pin", pin)
	var leaseOut struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(leaseRaw, &leaseOut); err != nil || leaseOut.LeaseID == "" {
		t.Fatal(err, string(leaseRaw))
	}
	callRaw := runCLI(t, aruBin, "call",
		"--lease", leaseOut.LeaseID, "--resource", "echo", "--tool", "echo",
		"--params", `{"message":"join-e2e"}`, "--call-id", "c_join_1",
		"--gateway", gwURL, "--token", agentToken, "--gateway-pin", pin)
	var callOut struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(callRaw, &callOut); err != nil || callOut.Status != "SUCCEEDED" {
		t.Fatalf("call: %s err=%v", callRaw, err)
	}
	runCLI(t, aruBin, "lease", "release", "--lease", leaseOut.LeaseID,
		"--gateway", gwURL, "--token", agentToken, "--gateway-pin", pin)
}

// 行为验收 2：邀请串作为 argv 被拒、版本不一致被拒（INVITE_VERSION_MISMATCH），
// 且两种失败下网关都没有收到 redeem（配对仍 open）。
func TestJoinRejectsArgvAndVersionMismatch(t *testing.T) {
	t.Parallel()
	gwURL, pin, admin, _, _, pairingID, secret, logs := setupJoinGateway(t, "argv-dev")
	invite := mustInvite(t, client.Invite{Addrs: []string{gwURL}, Pin: pin, PairingID: pairingID, Secret: secret})

	versionPayload := map[string]any{
		"v": 1, "release": "some-other-release", "addrs": []string{gwURL},
		"pin": pin, "pairing_id": pairingID, "secret": secret,
	}
	for _, tc := range []struct {
		name, stdin string
		args        []string
		code        int
		want        []string
	}{
		{"argv", "", []string{invite}, 2, []string{"stdin", "does not accept command-line arguments"}},
		{"version", inviteEncoded(t, versionPayload), nil, 1, []string{proto.INVITE_VERSION_MISMATCH}},
		{"empty", "", nil, 1, []string{proto.INVITE_INVALID}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stderr, stdout bytes.Buffer
			cmd := exec.Command(aruBin, append([]string{"join"}, tc.args...)...)
			cmd.Stdin = strings.NewReader(tc.stdin)
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			err := cmd.Run()
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) {
				t.Fatalf("expected non-zero exit error, got err=%v; stdout=%s stderr=%s", err, stdout.String(), stderr.String())
			}
			if exitErr.ExitCode() != tc.code {
				t.Fatalf("exit = %d, want %d; stdout: %s stderr: %s", exitErr.ExitCode(), tc.code, stdout.String(), stderr.String())
			}
			for _, text := range tc.want {
				mustContain(t, stderr.Bytes(), text)
			}
			assertNoSecrets(t, stderr.String(), secret)
			assertNoSecrets(t, stdout.String(), secret)
		})
	}
	if state := listedPairingState(t, gwURL, pin, admin, pairingID); state != "" {
		t.Fatalf("pairing state = %s, want unlisted (still open, no redeem)", state)
	}
	gwLogs := logs()
	if strings.Contains(gwLogs, "pairing redeemed") {
		t.Fatalf("gateway saw a redeem:\n%s", gwLogs)
	}
}

// 行为验收 3：首个地址 pin 不匹配（另一台真实网关、证书不同）、第二个地址
// 正确时用第二个成功且 node.json 记录的是第二个地址；全部 pin 不匹配时以
// GATEWAY_PIN_MISMATCH 失败，正确网关零请求。
func TestE2EJoinFallsBackToSecondAddr(t *testing.T) {
	t.Parallel()
	// 正确网关。
	gwURL, pin, admin, agentID, _, pairingID, secret, logs := setupJoinGateway(t, "fb-dev")
	// 诱饵网关：独立数据目录 → 独立 TLS 身份 → pin 必不相同。
	decoyDir := t.TempDir()
	runCLI(t, aruBin, "gateway", "init", "--data-dir", decoyDir)
	decoyURL, decoyPin, _ := startGatewayTLS(t, decoyDir)
	if decoyPin == pin {
		t.Fatal("decoy pin equals real pin; test setup broken")
	}

	nodeDir := t.TempDir()
	invite := mustInvite(t, client.Invite{Addrs: []string{decoyURL, gwURL}, Pin: pin, PairingID: pairingID, Secret: secret})
	jp := startJoin(t, invite, "--data-dir", nodeDir, "--device-name", "fb-dev", "--no-service")
	jp.waitLine(t, "等待控制端批准", 30*time.Second)
	runCLI(t, aruBin, "admin", "pairing", "approve", "--pairing-id", pairingID, "--resources", "echo",
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	if err := jp.waitExit(t, 30*time.Second); err != nil {
		t.Fatalf("join exit: %v\n%s", err, jp.output())
	}
	raw, err := os.ReadFile(filepath.Join(nodeDir, "node.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Gateway string `json:"gateway"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil || cfg.Gateway != gwURL {
		t.Fatalf("node.json gateway = %s err=%v, want %s", raw, err, gwURL)
	}
	gwLogs := waitGatewayLog(t, logs, "pairing redeemed pairing_id="+pairingID, 15*time.Second)
	if got := strings.Count(gwLogs, "pairing redeemed pairing_id="+pairingID); got != 1 {
		t.Fatalf("gateway redeem count = %d, want 1\n%s", got, gwLogs)
	}

	// 全部地址 pin 不匹配：邀请串只含诱饵地址。正确网关零请求、配对仍 open。
	pairing2Raw := runCLI(t, aruBin, "admin", "pairing", "create", "--grant-token-id", agentID,
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	var pairing2 struct {
		PairingID string `json:"pairing_id"`
		Secret    string `json:"secret"`
	}
	if err := json.Unmarshal(pairing2Raw, &pairing2); err != nil {
		t.Fatal(err, string(pairing2Raw))
	}
	decoyOnly := mustInvite(t, client.Invite{Addrs: []string{decoyURL}, Pin: pin, PairingID: pairing2.PairingID, Secret: pairing2.Secret})
	misOut := runJoinExpectFail(t, decoyOnly, "--data-dir", t.TempDir(), "--device-name", "fb2-dev")
	if !strings.Contains(string(misOut), proto.GATEWAY_PIN_MISMATCH) {
		t.Fatalf("pin mismatch output = %s", misOut)
	}
	assertNoSecrets(t, string(misOut), pairing2.Secret)
	if state := listedPairingState(t, gwURL, pin, admin, pairing2.PairingID); state != "" {
		t.Fatalf("pairing2 state = %s, want unlisted (still open)", state)
	}
	if gwLogs := logs(); strings.Contains(gwLogs, "pairing redeemed pairing_id="+pairing2.PairingID) {
		t.Fatalf("real gateway saw a redeem for pairing2:\n%s", gwLogs)
	}
}

// 行为验收 4：控制端 reject 后 join 以 PAIRING_REJECTED 退出，不写 node.json。
func TestE2EJoinAdminRejectLeavesNoConfig(t *testing.T) {
	t.Parallel()
	gwURL, pin, admin, _, _, pairingID, secret, _ := setupJoinGateway(t, "rej-dev")
	invite := mustInvite(t, client.Invite{Addrs: []string{gwURL}, Pin: pin, PairingID: pairingID, Secret: secret})
	nodeDir := t.TempDir()
	jp := startJoin(t, invite, "--data-dir", nodeDir, "--device-name", "rej-dev", "--no-service")
	jp.waitLine(t, "等待控制端批准", 30*time.Second)
	runCLI(t, aruBin, "admin", "pairing", "reject", "--pairing-id", pairingID,
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	exitErr := jp.waitExit(t, 30*time.Second)
	if exitErr == nil {
		t.Fatalf("join should fail after reject:\n%s", jp.output())
	}
	assertNoSecrets(t, jp.output(), secret)
	if _, err := os.Stat(filepath.Join(nodeDir, "node.json")); !os.IsNotExist(err) {
		t.Fatalf("node.json written after reject: %v", err)
	}
	if _, err := os.Stat(filepath.Join(nodeDir, "node.token")); !os.IsNotExist(err) {
		t.Fatalf("node.token written after reject: %v", err)
	}
}

// join 默认（无 --no-service）在写完 node.json 后安装常驻服务；无 systemd
// user 会话的环境里安装失败必须 fail loud：退出非零、报错附手工命令，
// node.json / node.token 保留。只在真没有 systemctl 的机器上运行（不真装
// 服务）；argv 断言由 node/service_install_test.go 的 fake runner 锁。
func TestE2EJoinDefaultInstallFailsWithoutSystemd(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("systemctl"); err == nil {
		t.Skip("systemctl exists on this machine; skip to avoid installing a real service")
	}
	gwURL, pin, admin, _, _, pairingID, secret, _ := setupJoinGateway(t, "svc-dev")
	invite := mustInvite(t, client.Invite{Addrs: []string{gwURL}, Pin: pin, PairingID: pairingID, Secret: secret})
	nodeDir := t.TempDir()
	jp := startJoin(t, invite, "--data-dir", nodeDir, "--device-name", "svc-dev")
	jp.waitLine(t, "等待控制端批准", 30*time.Second)
	runCLI(t, aruBin, "admin", "pairing", "approve", "--pairing-id", pairingID, "--resources", "echo",
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	exitErr := jp.waitExit(t, 30*time.Second)
	if exitErr == nil {
		t.Fatalf("join should fail loudly when service install fails:\n%s", jp.output())
	}
	out := jp.output()
	if !strings.Contains(out, "installing the service failed") {
		t.Fatalf("output missing install-failure line:\n%s", out)
	}
	if !strings.Contains(out, "aru node run --config ") {
		t.Fatalf("output missing manual command:\n%s", out)
	}
	assertNoSecrets(t, out, secret)
	cfgPath := filepath.Join(nodeDir, "node.json")
	fi, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatalf("node.json must survive install failure: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("node.json perm = %v, want 0600", fi.Mode().Perm())
	}
	if _, err := os.Stat(filepath.Join(nodeDir, "node.token")); err != nil {
		t.Fatalf("node.token must survive install failure: %v", err)
	}
}

// 行为验收 5：--config 与显式标志同给且值不同时报错，不静默覆盖。
func TestE2ENodeRunConfigFlagConflict(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfg := "https://gw-a:8443"
	token := "file-token-value"
	if err := writeRawNodeConfig(t, dir, cfg, "sha256:"+strings.Repeat("ab", 32), "conflict-dev", token); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "node.json")
	cases := [][]string{
		{"--config", cfgPath, "--gateway", "https://gw-b:8443"},
		{"--config", cfgPath, "--device", "other-dev"},
		{"--config", cfgPath, "--gateway-pin", "sha256:" + strings.Repeat("cd", 32)},
		{"--config", cfgPath, "--token", "another-token"},
	}
	for i, args := range cases {
		out := runExpectFail(t, aruBin, append([]string{"node", "run"}, args...)...)
		if !strings.Contains(string(out), "conflicts with") {
			t.Fatalf("case %d output = %s, want conflict error", i, out)
		}
	}
}

// 行为验收 6（#144 U1）：PTY 终端下 join 先打印一行提示，粘贴邀请串按回车
// 即继续——不发 EOF（不写 Ctrl-D、不关输入端）也应完成兑换。断言网关收到
// redeem 时输入端（pty master）仍处于打开状态：master 在测试全程不关闭，
// 「等待控制端批准」只在网关 redeem 落库成功后打印（node/join.go）。终端
// 判定用真 pty（linux；打不开的环境 Skip），不注入假判定。
func TestE2EJoinPTYEnterCompletesWithoutEOF(t *testing.T) {
	t.Parallel()
	master, slave := openTestPTY(t)
	var mu sync.Mutex
	var out bytes.Buffer
	go func() {
		tmp := make([]byte, 1024)
		for {
			n, err := master.Read(tmp)
			if n > 0 {
				mu.Lock()
				out.Write(tmp[:n])
				mu.Unlock()
			}
			if err != nil {
				return
			}
		}
	}()
	ptyOutput := func() string {
		mu.Lock()
		defer mu.Unlock()
		return out.String()
	}
	waitPTY := func(needle string, timeout time.Duration) {
		t.Helper()
		deadline := time.Now().Add(timeout)
		for time.Now().Before(deadline) {
			if strings.Contains(ptyOutput(), needle) {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("pty output missing %q within %s:\n%s", needle, timeout, ptyOutput())
	}

	gwURL, pin, admin, _, _, pairingID, secret, logs := setupJoinGateway(t, "pty-dev")
	invite := mustInvite(t, client.Invite{Addrs: []string{gwURL}, Pin: pin, PairingID: pairingID, Secret: secret})
	nodeDir := t.TempDir()
	cmd := exec.Command(aruBin, "join", "--data-dir", nodeDir, "--device-name", "pty-dev", "--no-service")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_, _ = cmd.Process.Wait()
		}
		// 只关不 join：reader goroutine 阻塞在不可中断的 pty read 上，
		// Close 不会唤醒它（与 mcp_install_test.go drainPTY 同款处理），
		// 等它退出会让 cleanup 卡死到测试超时。
		_ = master.Close()
	})

	// 真实交互顺序：终端先出现提示，用户才粘贴邀请串加回车；此后不关
	// master、不写 Ctrl-D，输入端保持打开直到测试结束。
	waitPTY("粘贴邀请串", 15*time.Second)
	if _, err := master.WriteString(invite + "\n"); err != nil {
		t.Fatal(err)
	}
	waitPTY("等待控制端批准", 30*time.Second)
	gwLogs := waitGatewayLog(t, logs, "pairing redeemed pairing_id="+pairingID, 15*time.Second)
	if got := strings.Count(gwLogs, "pairing redeemed pairing_id="+pairingID); got != 1 {
		t.Fatalf("gateway redeem count = %d, want 1 (redeem must happen while stdin is still open)\n%s", got, gwLogs)
	}
	runCLI(t, aruBin, "admin", "pairing", "approve", "--pairing-id", pairingID, "--resources", "echo",
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	waitPTY("aru node run --config ", 30*time.Second)
	if err := cmd.Wait(); err != nil {
		t.Fatalf("join exit: %v\n%s", err, ptyOutput())
	}
	if _, err := os.Stat(filepath.Join(nodeDir, "node.json")); err != nil {
		t.Fatalf("node.json must be written after a PTY join: %v", err)
	}
	t.Logf("pty transcript:\n%s", ptyOutput())
}

// writeRawNodeConfig 手工组装 node.json + node.token（消费侧形状已在
// TestE2EJoinHappyPathEcho 对 join 的真实产物做过字节断言）。
func writeRawNodeConfig(t *testing.T, dir, gwURL, pin, device, token string) error {
	t.Helper()
	tokenPath := filepath.Join(dir, "node.token")
	if err := os.WriteFile(tokenPath, []byte(token), 0o600); err != nil {
		return err
	}
	raw, err := json.Marshal(map[string]any{
		"gateway": gwURL, "gateway_pin": pin, "device": device, "token_file": tokenPath,
		"resources": []string{"echo"},
	})
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "node.json"), raw, 0o600)
}
