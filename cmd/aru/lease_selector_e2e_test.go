package main

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// startNodeCLI 启动带回显与假桌面适配器的节点进程（令牌由 admin device add
// 产生）；desktop 声明供授予谓词放行 desktop 申请（#17）。
func startNodeCLI(t *testing.T, aruBin, gwURL, token, device string) *exec.Cmd {
	t.Helper()
	nodeDir := t.TempDir()
	nd := exec.Command(aruBin, "node", "run",
		"--gateway", gwURL, "--token", token, "--device", device,
		"--data-dir", nodeDir, "--enable-echo", "--desktop-bin", fakeDesktopBin(t))
	startAndWait(t, nd, "connected boot_id=")
	return nd
}

// selectorE2ELease 发起 lease acquire 并解析 lease_id 与 device。
func selectorE2ELease(t *testing.T, gwURL, token string, args ...string) (string, string) {
	t.Helper()
	raw := runCLI(t, aruBin, append([]string{"lease", "acquire", "--holder", "aru-test", "--gateway", gwURL, "--token", token}, args...)...)
	var out struct {
		LeaseID string `json:"lease"`
		Device  string `json:"device"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.LeaseID == "" {
		t.Fatal(err, string(raw))
	}
	return out.LeaseID, out.Device
}

// TestE2ESelectorPlatformTag 是卡面 E2E-Assertion：真实 CLI 用 --platform
// 申请，调用，归还。覆盖三态（NO_MATCH / BUSY / DEVICE_UNAVAILABLE）、
// 忙时自动选下一台设备、--tag 匹配、--device 与 --platform 互斥。
// 跨发布边界：回显适配器是节点的假上游，断言它实际收到的 params 原样
// 出现在调用结果里，不只断言内部结构体。
func TestE2ESelectorPlatformTag(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", dir)
	addr := startAndWait(t, gw, "listening on ")
	gwURL := "http://" + addr

	agent := tokenJSON(t, runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "a",
		"--resources", "win1:echo,win1:desktop:agent-desktop,win2:echo,win2:desktop:agent-desktop", "--gateway", gwURL, "--token", admin))
	agentB := tokenJSON(t, runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "b",
		"--resources", "win1:echo,win1:desktop:agent-desktop,win2:echo,win2:desktop:agent-desktop", "--gateway", gwURL, "--token", admin))
	dev1 := tokenJSON(t, runCLI(t, aruBin, "admin", "device", "add", "--name", "win1",
		"--platform", "windows", "--tag", "vm", "--gateway", gwURL, "--token", admin))
	dev2 := tokenJSON(t, runCLI(t, aruBin, "admin", "device", "add", "--name", "win2",
		"--platform", "windows", "--gateway", gwURL, "--token", admin))
	if dev1.Token == "" || dev2.Token == "" {
		t.Fatal("empty node token")
	}
	nd1 := startNodeCLI(t, aruBin, gwURL, dev1.Token, "win1")
	startNodeCLI(t, aruBin, gwURL, dev2.Token, "win2")
	waitCLIStatus(t, gwURL, admin, "win1", "online")
	waitCLIStatus(t, gwURL, admin, "win2", "online")

	// --device 与 --platform 互斥。
	runCLIErr(t, "BAD_REQUEST", "lease", "acquire", "--holder", "aru-test", "--device", "win1", "--platform", "windows",
		"--resource", "echo", "--gateway", gwURL, "--token", agent.Token)

	// 三态之 NO_MATCH：平台或标签无匹配。
	runCLIErr(t, "NO_MATCH", "lease", "acquire", "--holder", "aru-test", "--platform", "linux",
		"--resource", "echo", "--gateway", gwURL, "--token", agent.Token)
	runCLIErr(t, "NO_MATCH", "lease", "acquire", "--holder", "aru-test", "--tag", "gpu",
		"--resource", "echo", "--gateway", gwURL, "--token", agent.Token)

	// --platform windows 申请：按名字序选中 win1。
	leaseA, device := selectorE2ELease(t, gwURL, agent.Token, "--platform", "windows", "--resource", "echo")
	if device != "win1" {
		t.Fatalf("platform=windows device=%s want win1", device)
	}

	// 调用：断言假上游（回显适配器）实际收到的 params 原样返回。
	raw := runCLI(t, aruBin, "call", "--lease", leaseA, "--resource", "echo", "--tool", "echo",
		"--params", `{"message":"selector-e2e"}`, "--gateway", gwURL, "--token", agent.Token)
	if !bytes.Contains(raw, []byte("SUCCEEDED")) || !bytes.Contains(raw, []byte("selector-e2e")) {
		t.Fatalf("call=%s", raw)
	}

	// 归还（卡面 E2E-Assertion 的第三步）。
	runCLI(t, aruBin, "lease", "release", "--lease", leaseA, "--gateway", gwURL, "--token", agent.Token)

	// 忙时自动选下一台：归还后回收序列让资源短暂 draining（互斥延续），
	// 用 waitAvailableAgain 让 B 在回收完成后持住 win1:desktop:agent-desktop；
	// A --platform windows --desktop 得 win2。
	leaseB := waitAvailableAgain(t, gwURL, agentB.Token, "win1", "desktop:agent-desktop")
	leaseC, device := selectorE2ELease(t, gwURL, agent.Token, "--platform", "windows", "--desktop")
	if device != "win2" {
		t.Fatalf("win1 busy, device=%s want win2", device)
	}
	// 两台 desktop 全忙：三态之 BUSY。
	runCLIErr(t, "BUSY", "lease", "acquire", "--holder", "aru-test", "--platform", "windows", "--desktop",
		"--gateway", gwURL, "--token", agent.Token)
	runCLI(t, aruBin, "lease", "release", "--lease", leaseC, "--gateway", gwURL, "--token", agent.Token)
	runCLI(t, aruBin, "lease", "release", "--lease", leaseB, "--gateway", gwURL, "--token", agentB.Token)

	// --tag vm 只匹配 win1。上一步归还触发 desktop 回收，draining 期间桌面
	// 仍与 echo 互斥（设计：互斥延续到清理完成），所以要 --wait 排队。
	leaseD, device := selectorE2ELease(t, gwURL, agent.Token, "--tag", "vm", "--resource", "echo", "--wait", "30s")
	if device != "win1" {
		t.Fatalf("tag=vm device=%s want win1", device)
	}
	runCLI(t, aruBin, "lease", "release", "--lease", leaseD, "--gateway", gwURL, "--token", agent.Token)

	// 三态之 DEVICE_UNAVAILABLE：唯一带 vm 标签的 win1 下线，不进队列立即报。
	if err := syscall.Kill(-nd1.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	waitCLIStatus(t, gwURL, admin, "win1", "offline")
	runCLIErr(t, "DEVICE_UNAVAILABLE", "lease", "acquire", "--holder", "aru-test", "--tag", "vm",
		"--resource", "echo", "--gateway", gwURL, "--token", agent.Token)
}

// TestE2EQueueMultiCandidateSecondFreesFirst 是卡面 E2E-Assertion：真实网关+
// 两节点按标签申请，两台都忙，后释放的第二台先空时等待中的 CLI 拿到第二台。
// 改回只排第一台会红。
func TestE2EQueueMultiCandidateSecondFreesFirst(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", dir)
	addr := startAndWait(t, gw, "listening on ")
	gwURL := "http://" + addr
	agentA := tokenJSON(t, runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "a",
		"--resources", "win1:echo,win2:echo", "--gateway", gwURL, "--token", admin))
	agentB := tokenJSON(t, runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "b",
		"--resources", "win1:echo,win2:echo", "--gateway", gwURL, "--token", admin))
	waiter := tokenJSON(t, runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "c",
		"--resources", "win1:echo,win2:echo", "--gateway", gwURL, "--token", admin))
	dev1 := tokenJSON(t, runCLI(t, aruBin, "admin", "device", "add", "--name", "win1",
		"--platform", "windows", "--tag", "vm", "--gateway", gwURL, "--token", admin))
	dev2 := tokenJSON(t, runCLI(t, aruBin, "admin", "device", "add", "--name", "win2",
		"--platform", "windows", "--tag", "vm", "--gateway", gwURL, "--token", admin))
	startNodeCLI(t, aruBin, gwURL, dev1.Token, "win1")
	startNodeCLI(t, aruBin, gwURL, dev2.Token, "win2")
	waitCLIStatus(t, gwURL, admin, "win1", "online")
	waitCLIStatus(t, gwURL, admin, "win2", "online")
	leaseA, _ := selectorE2ELease(t, gwURL, agentA.Token, "--device", "win1", "--resource", "echo")
	leaseB, _ := selectorE2ELease(t, gwURL, agentB.Token, "--device", "win2", "--resource", "echo")
	done := make(chan []byte, 1)
	go func() {
		out, err := exec.Command(aruBin, "lease", "acquire", "--holder", "aru-test", "--tag", "vm", "--resource", "echo",
			"--wait", "30s", "--gateway", gwURL, "--token", waiter.Token).CombinedOutput()
		if err != nil {
			done <- append(out, []byte("\n"+err.Error())...)
			return
		}
		done <- out
	}()
	runCLI(t, aruBin, "lease", "release", "--lease", leaseB, "--gateway", gwURL, "--token", agentB.Token)
	var raw []byte
	select {
	case raw = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("waiter CLI did not get a lease after win2 released")
	}
	var out struct {
		LeaseID string `json:"lease"`
		Device  string `json:"device"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.Device != "win2" {
		t.Fatalf("waiter device=%s lease=%s body=%s, want win2", out.Device, out.LeaseID, raw)
	}
	_ = leaseA
}
