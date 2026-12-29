package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/lease"
)

// startGatewayProc 启动真实网关进程，extraEnv 传给进程（如 ARU_CALL_TIMEOUT）。
func startGatewayProc(t *testing.T, dir string, extraEnv ...string) string {
	t.Helper()
	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", dir)
	gw.Env = append(os.Environ(), extraEnv...)
	addr := startAndWait(t, gw, "listening on ")
	return "http://" + addr
}

// startNodeProc 启动真实节点进程，返回停止函数与进程（供 SIGSTOP/SIGKILL）。
func startNodeProc(t *testing.T, gwURL, nodeTok, device, dataDir string) (func(), *exec.Cmd) {
	t.Helper()
	nd := exec.Command(aruBin, "node", "run",
		"--gateway", gwURL, "--token", nodeTok, "--device", device,
		"--data-dir", dataDir, "--enable-echo")
	startAndWait(t, nd, "connected boot_id=")
	return func() {
		if nd.Process != nil {
			_ = syscall.Kill(-nd.Process.Pid, syscall.SIGKILL)
			_, _ = nd.Process.Wait()
		}
	}, nd
}

// setupE2E 建一套真实网关（可指定服务端调用超时秒数，0 用默认）+ 令牌环境。
func setupE2E(t *testing.T, callTimeoutSecs int) (gwURL, admin, agent, nodeTok string) {
	t.Helper()
	dir := t.TempDir()
	admin = strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	env := []string(nil)
	if callTimeoutSecs > 0 {
		env = append(env, "ARU_CALL_TIMEOUT="+strconv.Itoa(callTimeoutSecs))
	}
	gwURL = startGatewayProc(t, dir, env...)
	agentRaw := runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "u1",
		"--resources", "mac1:echo", "--gateway", gwURL, "--token", admin)
	var agentOut struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(agentRaw, &agentOut); err != nil {
		t.Fatal(err, string(agentRaw))
	}
	devRaw := runCLI(t, aruBin, "admin", "device", "add", "--name", "mac1", "--gateway", gwURL, "--token", admin)
	var devOut struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(devRaw, &devOut); err != nil {
		t.Fatal(err, string(devRaw))
	}
	return gwURL, admin, agentOut.Token, devOut.Token
}

func statusResourceState(raw []byte, device, resource string) (string, bool) {
	var parsed struct {
		Devices []struct {
			Name      string `json:"name"`
			Resources []struct {
				Resource string `json:"resource"`
				State    string `json:"state"`
			} `json:"resources"`
		} `json:"devices"`
	}
	if json.Unmarshal(raw, &parsed) != nil {
		return "", false
	}
	for _, d := range parsed.Devices {
		if d.Name != device {
			continue
		}
		for _, r := range d.Resources {
			if r.Resource == resource {
				return r.State, true
			}
		}
	}
	return "", false
}

// statusResourceAvailable 对应状态接口的空闲语义：目标设备必须存在，
// 资源未列出或显式 state=available 才算可用；无效 JSON 不判为可用。
func statusResourceAvailable(raw []byte, device, resource string) bool {
	var parsed struct {
		Devices []struct {
			Name      string `json:"name"`
			Resources []struct {
				Resource string `json:"resource"`
				State    string `json:"state"`
			} `json:"resources"`
		} `json:"devices"`
	}
	if json.Unmarshal(raw, &parsed) != nil {
		return false
	}
	for _, d := range parsed.Devices {
		if d.Name != device {
			continue
		}
		for _, r := range d.Resources {
			if r.Resource == resource {
				return r.State == lease.StateAvailable
			}
		}
		return true
	}
	return false
}

// waitStatusResources 轮询 aru status 直到设备上没有 quarantined/draining 行。
// held 占用行仍会出现，不代表资源不可用。
func waitStatusResources(t *testing.T, gwURL, admin, device string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		out, err := exec.Command(aruBin, "status", "--gateway", gwURL, "--token", admin).CombinedOutput()
		if err == nil {
			var parsed struct {
				Devices []struct {
					Name      string `json:"name"`
					Resources []struct {
						State string `json:"state"`
					} `json:"resources"`
				} `json:"devices"`
			}
			if json.Unmarshal(out, &parsed) == nil {
				found, blocked := false, false
				for _, d := range parsed.Devices {
					if d.Name != device {
						continue
					}
					found = true
					for _, r := range d.Resources {
						if r.State == "quarantined" || r.State == "draining" {
							blocked = true
						}
					}
				}
				if found && !blocked {
					return
				}
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("device %s resources never returned to available", device)
}

// waitAvailableAgain 轮询重新申请直到成功（BUSY=旧占用未释放，
// DEVICE_UNAVAILABLE=draining/quarantined 未清）：资源真正放回可用才通过。
func waitAvailableAgain(t *testing.T, gwURL, agent, device, resource string) string {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		out, err := exec.Command(aruBin, "lease", "acquire", "--holder", "aru-test", "--device", device, "--resource", resource,
			"--gateway", gwURL, "--token", agent).CombinedOutput()
		if err == nil {
			var out2 struct {
				LeaseID string `json:"lease"`
			}
			if json.Unmarshal(out, &out2) == nil && out2.LeaseID != "" {
				return out2.LeaseID
			}
		}
		time.Sleep(300 * time.Millisecond)
	}
	t.Fatalf("resource %s on %s never became acquirable again", resource, device)
	return ""
}

// 反例 11（简版）：租约过期后网关下令，真实节点进程完成回收序列，
// 资源经 aru status 显示恢复可用，可再次申请。
func TestE2ELeaseExpiryReclaim(t *testing.T) {
	t.Parallel()
	gwURL, admin, agent, nodeTok := setupE2E(t, 0)
	nodeDir := t.TempDir()
	stopNode, _ := startNodeProc(t, gwURL, nodeTok, "mac1", nodeDir)
	defer stopNode()
	waitCLIStatus(t, gwURL, admin, "mac1", "online")

	leaseRaw := runCLI(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--resource", "echo",
		"--ttl", "1s", "--gateway", gwURL, "--token", agent)
	var leaseOut struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(leaseRaw, &leaseOut); err != nil {
		t.Fatal(err, string(leaseRaw))
	}

	// 过期：sweep 标记待回收并下发，节点完成回收序列后资源放回。
	newID := waitAvailableAgain(t, gwURL, agent, "mac1", "echo")
	if newID == leaseOut.LeaseID {
		t.Fatalf("expected fresh lease, got %s", newID)
	}
	// aru status 显示无异常状态行（资源层 available）。
	waitStatusResources(t, gwURL, admin, "mac1")
}

// 反例 8（E2E）：断线时在途调用返回 RESULT_UNKNOWN，不被重发
// （假上游调用次数停在断线前的 1 次）；节点重启后 RESULT_UNKNOWN 定为
// 终态 LOST，租约判丢失走回收，资源恢复。
func TestE2EDisconnectResultUnknown(t *testing.T) {
	t.Parallel()
	gwURL, admin, agent, nodeTok := setupE2E(t, 2)
	nodeDir := t.TempDir()
	stopNode, nd := startNodeProc(t, gwURL, nodeTok, "mac1", nodeDir)
	defer stopNode()
	waitCLIStatus(t, gwURL, admin, "mac1", "online")

	leaseRaw := runCLI(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--resource", "echo",
		"--ttl", "30m", "--gateway", gwURL, "--token", agent)
	var leaseOut struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(leaseRaw, &leaseOut); err != nil {
		t.Fatal(err, string(leaseRaw))
	}

	// 第一次调用成功：假上游执行 1 次。
	callRaw := runCLI(t, aruBin, "call",
		"--lease", leaseOut.LeaseID, "--resource", "echo", "--tool", "echo",
		"--params", `{"n":1}`, "--call-id", "c_ok",
		"--gateway", gwURL, "--token", agent)
	if !bytes.Contains(callRaw, []byte("SUCCEEDED")) {
		t.Fatalf("first call want SUCCEEDED got %s", callRaw)
	}
	invLog := filepath.Join(nodeDir, "echo-invocations.jsonl")
	countInvocations := func() int {
		t.Helper()
		b, err := os.ReadFile(invLog)
		if err != nil {
			if os.IsNotExist(err) {
				return 0
			}
			t.Fatal(err)
		}
		n := 0
		sc := bufio.NewScanner(bytes.NewReader(b))
		for sc.Scan() {
			if strings.TrimSpace(sc.Text()) != "" {
				n++
			}
		}
		return n
	}
	if got := countInvocations(); got != 1 {
		t.Fatalf("upstream invocations=%d want=1", got)
	}

	// 暂停节点后发起调用：消息已下发但节点不执行；强杀节点触发断线，
	// 网关服务端超时返回 RESULT_UNKNOWN。
	if err := syscall.Kill(-nd.Process.Pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	callRaw = runCLI(t, aruBin, "call",
		"--lease", leaseOut.LeaseID, "--resource", "echo", "--tool", "echo",
		"--params", `{"n":2}`, "--call-id", "c_lost",
		"--gateway", gwURL, "--token", agent)
	if !bytes.Contains(callRaw, []byte("RESULT_UNKNOWN")) {
		t.Fatalf("call during disconnect want RESULT_UNKNOWN got %s", callRaw)
	}
	// 不被重发：断线中的调用没有执行，上游计数保持 1。
	if got := countInvocations(); got != 1 {
		t.Fatalf("upstream invoked during disconnect: %d want=1", got)
	}
	// RESULT_UNKNOWN 不是终态：此时查询返回 RESULT_UNKNOWN。
	resRaw := runCLI(t, aruBin, "call", "result", "--id", "c_lost", "--gateway", gwURL, "--token", agent)
	if !bytes.Contains(resRaw, []byte("RESULT_UNKNOWN")) {
		t.Fatalf("call result want RESULT_UNKNOWN got %s", resRaw)
	}

	// 节点重启：启动 ID 变更，网关判租约丢失、RESULT_UNKNOWN 定终态 LOST。
	if err := syscall.Kill(-nd.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_, _ = nd.Process.Wait()
	_, _ = startNodeProc(t, gwURL, nodeTok, "mac1", nodeDir)
	waitCLIStatus(t, gwURL, admin, "mac1", "online")
	resRaw = runCLI(t, aruBin, "call", "result", "--id", "c_lost", "--gateway", gwURL, "--token", agent)
	if !bytes.Contains(resRaw, []byte("LOST")) {
		t.Fatalf("call result after node restart want LOST got %s", resRaw)
	}
	// 丢失租约走回收：资源恢复可用；上游调用次数不再增长。
	waitAvailableAgain(t, gwURL, agent, "mac1", "echo")
	waitStatusResources(t, gwURL, admin, "mac1")
	if got := countInvocations(); got != 1 {
		t.Fatalf("upstream invocations after reclaim=%d want=1", got)
	}
}

// 强制回收 CLI：aru admin lease revoke 走同一回收序列，资源恢复可用；
// admin device clear 对在线无隔离设备返回 cleared 空列表。
func TestE2EAdminRevokeAndClear(t *testing.T) {
	t.Parallel()
	gwURL, admin, agent, nodeTok := setupE2E(t, 0)
	nodeDir := t.TempDir()
	stopNode, _ := startNodeProc(t, gwURL, nodeTok, "mac1", nodeDir)
	defer stopNode()
	waitCLIStatus(t, gwURL, admin, "mac1", "online")

	leaseRaw := runCLI(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--resource", "echo",
		"--ttl", "30m", "--gateway", gwURL, "--token", agent)
	var leaseOut struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(leaseRaw, &leaseOut); err != nil {
		t.Fatal(err, string(leaseRaw))
	}
	runCLI(t, aruBin, "admin", "lease", "revoke", "--id", strings.SplitN(leaseOut.LeaseID, ".", 2)[0], "--gateway", gwURL, "--token", admin)

	// revoke 后资源恢复（echo 资源在回收成功后放回），可重新申请。
	waitAvailableAgain(t, gwURL, agent, "mac1", "echo")
	waitStatusResources(t, gwURL, admin, "mac1")

	// device clear 冒烟：在线设备无隔离资源，返回 cleared 空资源列表。
	clearRaw := runCLI(t, aruBin, "admin", "device", "clear", "--name", "mac1", "--gateway", gwURL, "--token", admin)
	if !bytes.Contains(clearRaw, []byte(`"cleared"`)) {
		t.Fatalf("device clear output missing cleared, got %s", clearRaw)
	}
}

// R45/#35 端到端：整租约回收因终止归属进程失败（lease.json 启动时间不匹配，
// 不误杀）进隔离、目录保留；修复故障后 admin device clear 补完原回收：
// 目录被删除、资源可再申请。节点只在网关声明 lease_ended=true 时删目录——
// 目录消失本身即网关帧带标记的端到端证据（帧字节由 gateway 包
// TestClearDispatchGroupsTargetsByLease 锁定）。删掉 runClear 的补完分支或
// 恢复「取第一个 LeaseID」的旧帧构造会红。
func TestE2EClearCompletesFailedReclaim(t *testing.T) {
	t.Parallel()
	gwURL, admin, agent, nodeTok := setupE2E(t, 0)
	nodeDir := t.TempDir()
	stopNode, _ := startNodeProc(t, gwURL, nodeTok, "mac1", nodeDir)
	defer stopNode()
	waitCLIStatus(t, gwURL, admin, "mac1", "online")

	leaseRaw := runCLI(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--resource", "echo",
		"--ttl", "30m", "--gateway", gwURL, "--token", agent)
	var leaseOut struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(leaseRaw, &leaseOut); err != nil {
		t.Fatal(err, string(leaseRaw))
	}
	leaseID := leaseOut.LeaseID

	// 注入故障：lease.json 声明测试进程自身的 PID 且启动时间不匹配 →
	// 归属无法确认，回收终止步骤失败（不误杀测试进程）。
	leaseDir := filepath.Join(nodeDir, "leases", bareLeaseID(leaseID))
	if err := os.MkdirAll(leaseDir, 0o700); err != nil {
		t.Fatal(err)
	}
	procJSON, err := json.Marshal(map[string]any{"pid": os.Getpid(), "start_time": "0"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(leaseDir, "lease.json"), procJSON, 0o600); err != nil {
		t.Fatal(err)
	}

	runCLI(t, aruBin, "admin", "lease", "revoke", "--id", strings.SplitN(leaseID, ".", 2)[0], "--gateway", gwURL, "--token", admin)

	// 回收失败：资源隔离、目录保留。
	deadline := time.Now().Add(10 * time.Second)
	for {
		out := runCLI(t, aruBin, "status", "--gateway", gwURL, "--token", admin)
		if state, ok := statusResourceState(out, "mac1", "echo"); ok && state == "quarantined" {
			break
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("echo not quarantined after failed reclaim: %s", out)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if _, err := os.Stat(filepath.Join(leaseDir, "lease.json")); err != nil {
		t.Fatalf("lease dir must survive the failed reclaim: %v", err)
	}

	// 修复故障（移除坏的 lease.json，归属进程已不存在），admin clear 补完。
	if err := os.Remove(filepath.Join(leaseDir, "lease.json")); err != nil {
		t.Fatal(err)
	}
	runCLI(t, aruBin, "admin", "device", "clear", "--name", "mac1", "--gateway", gwURL, "--token", admin)

	// 补完成功：租约目录消失、资源放回可再申（新租约 ID 不同）。
	deadline = time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(leaseDir); os.IsNotExist(err) {
			break
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("lease dir %s still present after admin clear", leaseDir)
		}
		time.Sleep(100 * time.Millisecond)
	}
	newID := waitAvailableAgain(t, gwURL, agent, "mac1", "echo")
	if newID == leaseID {
		t.Fatalf("expected fresh lease, got %s", newID)
	}
	waitStatusResources(t, gwURL, admin, "mac1")
}

func TestE2EReclaimQuarantinesOnlyFailedResource(t *testing.T) {
	t.Parallel()
	gwURL, admin, _, device := setupE2E(t, 0)
	agent := mustAgentToken(t, gwURL, admin, "reclaim-e2e", "mac1:desktop:agent-desktop,mac1:browser:webbridge:e2e,mac1:exec", "exec")
	fakeWebBridge := filepath.Join(t.TempDir(), "fake-webbridge")
	writeFakeWebBridge(t, fakeWebBridge)
	nodeDir := t.TempDir()
	extensionState := filepath.Join(t.TempDir(), "extension-state")
	if err := os.WriteFile(extensionState, []byte("true"), 0o600); err != nil {
		t.Fatal(err)
	}
	capture := filepath.Join(t.TempDir(), "webbridge.jsonl")
	config, err := json.Marshal(map[string]any{"profiles": []any{map[string]any{
		"name": "e2e", "command": fakeWebBridge, "args": []string{"--addr", "127.0.0.1:{port}", "--capture", capture, "--extension-state", extensionState},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nodeDir, "webbridge.json"), config, 0o600); err != nil {
		t.Fatal(err)
	}
	desktopBin := filepath.Join(t.TempDir(), "fake-desktop")
	if err := os.WriteFile(desktopBin, []byte(`#!/bin/sh
echo '{"data":[{"id":"w1"}]}'
`), 0o700); err != nil {
		t.Fatal(err)
	}
	node := exec.Command(aruBin, "node", "run", "--gateway", gwURL, "--token", device,
		"--device", "mac1", "--data-dir", nodeDir, "--desktop-bin", desktopBin, "--allow-exec")
	startAndWait(t, node, "connected boot_id=")
	waitCLIStatus(t, gwURL, admin, "mac1", "online")
	waitWebBridgeResourceState(t, gwURL, admin, "mac1", "browser:webbridge:e2e", "")
	leaseRaw := runCLI(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--desktop", "--browser", "webbridge:e2e", "--resource", "exec",
		"--gateway", gwURL, "--token", agent)
	var leaseOut struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(leaseRaw, &leaseOut); err != nil {
		t.Fatal(err, string(leaseRaw))
	}
	callRaw := runCLI(t, aruBin, "call", "--lease", leaseOut.LeaseID, "--resource", "browser:webbridge:e2e",
		"--tool", "screenshot", "--params", `{}`, "--call-id", "reclaim-browser-call", "--gateway", gwURL, "--token", agent)
	var callResult struct{ Status string }
	if err := json.Unmarshal(callRaw, &callResult); err != nil || callResult.Status != "SUCCEEDED" {
		t.Fatalf("browser call must succeed before disconnect: %s, decode=%v", callRaw, err)
	}
	if err := os.WriteFile(extensionState, []byte("false"), 0o600); err != nil {
		t.Fatal(err)
	}
	leaseDir := filepath.Join(nodeDir, "leases", strings.SplitN(leaseOut.LeaseID, ".", 2)[0])
	if err := os.MkdirAll(leaseDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(leaseDir, "previous-holder.txt"), []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	runCLI(t, aruBin, "lease", "release", "--lease", leaseOut.LeaseID, "--gateway", gwURL, "--token", agent)
	waitBrowserOnlyQuarantined := func() {
		deadline := time.Now().Add(10 * time.Second)
		poll := time.NewTicker(50 * time.Millisecond)
		defer poll.Stop()
		for {
			out := runCLI(t, aruBin, "status", "--gateway", gwURL, "--token", admin)
			browserState, browserOK := statusResourceState(out, "mac1", "browser:webbridge:e2e")
			if browserOK && browserState == "quarantined" &&
				statusResourceAvailable(out, "mac1", "desktop:agent-desktop") &&
				statusResourceAvailable(out, "mac1", "exec") {
				return
			}
			if !time.Now().Before(deadline) {
				t.Fatalf("resource states after browser cleanup failure=%s, want browser:webbridge:e2e quarantined only", out)
			}
			<-poll.C
		}
	}
	waitBrowserOnlyQuarantined()
	if _, err := os.Stat(leaseDir); !os.IsNotExist(err) {
		t.Fatalf("lease directory must be removed after per-resource cleanup failure, stat err=%v", err)
	}
	// 无在途调用且无残留进程的扩展离线（actor_possible=false）：仅隔离浏览器自身，
	// 再次申请该浏览器槽位仍返回 DEVICE_UNAVAILABLE，而同机桌面（含 exec）可正常获取并归还。
	// 有未返回调用（actor_possible=true）时桌面仍被阻断由
	// gateway TestE2EInflightReturnSelfHealsThroughGatewayAndNode/browser_and_fs 覆盖。
	if out, err := exec.Command(aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--browser", "webbridge:e2e", "--gateway", gwURL, "--token", agent).CombinedOutput(); err == nil || !bytes.Contains(out, []byte("DEVICE_UNAVAILABLE")) {
		t.Fatalf("browser acquire while quarantined want DEVICE_UNAVAILABLE, err=%v output=%s", err, out)
	}
	acquireAndRelease := func(extraArgs ...string) {
		args := append([]string{"lease", "acquire", "--holder", "aru-test", "--device", "mac1"}, extraArgs...)
		args = append(args, "--gateway", gwURL, "--token", agent)
		raw := runCLI(t, aruBin, args...)
		var acquired struct {
			LeaseID string `json:"lease"`
		}
		if err := json.Unmarshal(raw, &acquired); err != nil || acquired.LeaseID == "" {
			t.Fatalf("acquire %v failed to decode lease id: %s err=%v", extraArgs, raw, err)
		}
		runCLI(t, aruBin, "lease", "release", "--lease", acquired.LeaseID, "--gateway", gwURL, "--token", agent)
		waitBrowserOnlyQuarantined()
	}
	acquireAndRelease("--desktop")
	acquireAndRelease("--desktop", "--resource", "exec")
	if err := os.WriteFile(extensionState, []byte("true"), 0o600); err != nil {
		t.Fatal(err)
	}
	clearRaw := runCLI(t, aruBin, "admin", "device", "clear", "--name", "mac1", "--gateway", gwURL, "--token", admin)
	if !bytes.Contains(clearRaw, []byte("browser:webbridge:e2e")) {
		t.Fatalf("admin clear did not target only quarantined browser resource: %s", clearRaw)
	}
	waitStatusResources(t, gwURL, admin, "mac1")
	clearedLease := runCLI(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--desktop", "--browser", "webbridge:e2e", "--resource", "exec",
		"--gateway", gwURL, "--token", agent)
	if !bytes.Contains(clearedLease, []byte("lease_id")) {
		t.Fatalf("all resources should be acquirable after admin clear: %s", clearedLease)
	}
}

func TestE2ENodeRestartDesktopStaysQuarantinedUntilAdminClear(t *testing.T) {
	t.Parallel()
	gwURL, admin, _, nodeTok := setupE2E(t, 0)
	agentRaw := runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "u1",
		"--resources", "mac1:desktop:agent-desktop", "--gateway", gwURL, "--token", admin)
	var agentOut struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(agentRaw, &agentOut); err != nil {
		t.Fatal(err, string(agentRaw))
	}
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
	startNode := func() (func(), *exec.Cmd) {
		nd := exec.Command(aruBin, "node", "run", "--gateway", gwURL, "--token", nodeTok,
			"--device", "mac1", "--data-dir", nodeDir, "--desktop-bin", desktopBin, "--enable-echo")
		startAndWait(t, nd, "connected boot_id=")
		return func() {
			if nd.Process != nil {
				_ = syscall.Kill(-nd.Process.Pid, syscall.SIGKILL)
				_, _ = nd.Process.Wait()
			}
		}, nd
	}
	stopNode, nd := startNode()
	defer func() { stopNode() }()
	waitCLIStatus(t, gwURL, admin, "mac1", "online")
	runCLI(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1", "--resource", "desktop:agent-desktop",
		"--gateway", gwURL, "--token", agentOut.Token)
	if err := syscall.Kill(-nd.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_, _ = nd.Process.Wait()
	stopNode, _ = startNode()
	waitCLIStatus(t, gwURL, admin, "mac1", "online")

	quarantined := func() bool {
		out := runCLI(t, aruBin, "status", "--gateway", gwURL, "--token", admin)
		state, ok := statusResourceState(out, "mac1", "desktop:agent-desktop")
		return ok && state == "quarantined"
	}
	deadline := time.Now().Add(10 * time.Second)
	for !quarantined() {
		if time.Now().After(deadline) {
			t.Fatal("desktop resource did not become quarantined after node restart")
		}
		time.Sleep(50 * time.Millisecond)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if !quarantined() {
			t.Fatal("desktop resource escaped quarantine before admin clear")
		}
		time.Sleep(100 * time.Millisecond)
	}
	runCLI(t, aruBin, "admin", "device", "clear", "--name", "mac1", "--gateway", gwURL, "--token", admin)
	waitAvailableAgain(t, gwURL, agentOut.Token, "mac1", "desktop:agent-desktop")
}
