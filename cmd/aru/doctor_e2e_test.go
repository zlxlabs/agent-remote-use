package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/node"
)

// writeDoctorE2EFakeDesktop 写一个与真实上游同形状的假 agent-desktop：
// list-windows 返回 1 个窗口；DOCTOR_FAIL_MARKER 文件存在时 list-windows
// 以非零退出（调用失败路径用），其余命令退出 1。
func writeDoctorE2EFakeDesktop(t *testing.T, marker string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "agent-desktop")
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"list-windows\" ]; then\n" +
		"  if [ -f \"$DOCTOR_FAIL_MARKER\" ]; then exit 1; fi\n" +
		"  echo '{\"command\":\"list-windows\",\"data\":[{\"id\":\"1\",\"title\":\"Synthetic title\",\"app_name\":\"Synthetic app\",\"pid\":1,\"bounds\":{},\"is_focused\":false,\"visible\":true,\"accessible\":true,\"process_instance\":\"synthetic-process\"}],\"ok\":true,\"version\":\"1.0.2\"}'\n" +
		"  exit 0\n" +
		"fi\n" +
		"exit 1\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

// writeDoctorE2EControlConfig 写出与 aru up 同形状的 config.json（https 地址
// + 真 pin + Agent 令牌文件），返回作为 XDG_CONFIG_HOME 的目录。
func writeDoctorE2EControlConfig(t *testing.T, gwURL, pin, agentToken string) string {
	t.Helper()
	dir := t.TempDir()
	cfgDir := filepath.Join(dir, "aru")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	tokenPath := filepath.Join(cfgDir, "agent.token")
	if err := os.WriteFile(tokenPath, []byte(agentToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := `{"gateway":` + quoteJSON(gwURL) + `,"gateway_pin":` + quoteJSON(pin) +
		`,"token_file":` + quoteJSON(tokenPath) + `}`
	if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func quoteJSON(s string) string {
	raw, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

// doctorE2EStack 起 TLS 网关 + 带 desktop 的真实节点进程（startAndWait 已注册
// 进程组清理），返回组装好的连接参数；doctor e2e 的两个用例共用同一条真实链路。
func doctorE2EStack(t *testing.T, marker string) (gwURL, pin, admin, agent string) {
	t.Helper()
	dir := t.TempDir()
	admin = strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gwCmd := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--tls", "--data-dir", dir)
	addr := startAndWait(t, gwCmd, "listening on ")
	gwURL = "https://" + addr
	pin = strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "tls-pin", "--data-dir", dir)))
	agRaw := runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent",
		"--user", "u1", "--resources", "mac1:desktop:agent-desktop",
		"--gateway", gwURL, "--gateway-pin", pin, "--token", admin)
	var agentOut struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(agRaw, &agentOut); err != nil || agentOut.Token == "" {
		t.Fatalf("agent token: %v %s", err, agRaw)
	}
	agent = agentOut.Token
	devRaw := runCLI(t, aruBin, "admin", "device", "add", "--name", "mac1",
		"--gateway", gwURL, "--gateway-pin", pin, "--token", admin)
	var devOut struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(devRaw, &devOut); err != nil || devOut.Token == "" {
		t.Fatalf("device token: %v %s", err, devRaw)
	}
	nodeDir := t.TempDir()
	bin := writeDoctorE2EFakeDesktop(t, marker)
	nd := exec.Command(aruBin, "node", "run",
		"--gateway", gwURL, "--gateway-pin", pin, "--token", devOut.Token,
		"--device", "mac1", "--data-dir", nodeDir, "--desktop-bin", bin)
	nd.Env = append(os.Environ(), "DOCTOR_FAIL_MARKER="+marker)
	startAndWait(t, nd, "connected boot_id=")
	doctorE2EWaitDevice(t, gwURL, pin, admin)
	return gwURL, pin, admin, agent
}

func doctorE2EWaitDevice(t *testing.T, gwURL, pin, admin string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		out, err := exec.Command(aruBin, "status", "--gateway", gwURL, "--gateway-pin", pin,
			"--token", admin).CombinedOutput()
		if err == nil && bytes.Contains(out, []byte(`"name":"mac1"`)) &&
			bytes.Contains(out, []byte(`"status":"online"`)) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("device mac1 never came online")
}

// doctorE2ERun 以指定 XDG 目录运行顶层 aru doctor --device mac1 --test。
func doctorE2ERun(t *testing.T, xdgConfig string) ([]byte, error) {
	t.Helper()
	cmd := exec.Command(aruBin, "doctor", "--device", "mac1", "--test", "--json")
	cmd.Env = append(os.Environ(), "XDG_CONFIG_HOME="+xdgConfig, "XDG_DATA_HOME="+t.TempDir())
	return cmd.CombinedOutput()
}

type doctorE2EReport struct {
	Roles  []string `json:"roles"`
	Checks []struct {
		Status string `json:"status"`
		Name   string `json:"name"`
		Detail string `json:"detail"`
		Next   string `json:"next"`
	} `json:"checks"`
	Test *struct {
		Device   string `json:"device"`
		Resource string `json:"resource"`
		LeaseID  string `json:"lease_id"`
		Stage    string `json:"stage"`
		OK       bool   `json:"ok"`
		Windows  *int   `json:"windows"`
		Detail   string `json:"detail"`
	} `json:"test"`
	Failed int `json:"failed_count"`
}

func parseDoctorE2EReport(t *testing.T, out []byte) doctorE2EReport {
	t.Helper()
	// stdout 是单行 JSON；失败时 stderr 的 doctor-check-failed 行会混进
	// CombinedOutput，按首尾花括号截取 JSON 部分再解析。
	start, end := bytes.IndexByte(out, '{'), bytes.LastIndexByte(out, '}')
	if start < 0 || end <= start {
		t.Fatalf("doctor output has no json object:\n%s", out)
	}
	var rep doctorE2EReport
	if err := json.Unmarshal(out[start:end+1], &rep); err != nil {
		t.Fatalf("doctor output is not json: %v\n%s", err, out)
	}
	return rep
}

// doctorE2ELeaseStateReleased 判定网关是否已接受归还：最终归还、release 或
// release_offline 待回收都代表归还请求；其他回收原因不代表归还。
func doctorE2ELeaseStateReleased(releasedAt *int64, reclaimPending bool, reclaimReason string) bool {
	if reclaimPending {
		return reclaimReason == "release" || reclaimReason == "release_offline"
	}
	return releasedAt != nil
}

type doctorE2ELeaseSnapshot struct {
	ReleasedAt     *int64 `json:"released_at"`
	ReclaimPending bool   `json:"reclaim_pending"`
	ReclaimReason  string `json:"reclaim_reason"`
}

// doctorE2ELeaseSnapshotGet 用 Agent 令牌读取租约状态。
func doctorE2ELeaseSnapshotGet(t *testing.T, gwURL, pin, agent, leaseID string) doctorE2ELeaseSnapshot {
	t.Helper()
	raw := runCLI(t, aruBin, "lease", "get", "--lease", leaseID,
		"--gateway", gwURL, "--gateway-pin", pin, "--token", agent)
	var out doctorE2ELeaseSnapshot
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("lease get: %v\n%s", err, raw)
	}
	return out
}

// doctorE2ELeaseReleased 等待归还状态经过网关的短暂回收转换窗口。
// applyReclaimResult 先清除 pending 标记、再写 released_at；转换窗口内不接受
// 空状态，也不把其他回收原因误判为此次 doctor release。
func doctorE2ELeaseReleased(t *testing.T, gwURL, pin, agent, leaseID string) (bool, doctorE2ELeaseSnapshot) {
	t.Helper()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	timeout := time.NewTimer(15 * time.Second)
	defer timeout.Stop()
	state := doctorE2ELeaseSnapshotGet(t, gwURL, pin, agent, leaseID)
	for {
		if doctorE2ELeaseStateReleased(state.ReleasedAt, state.ReclaimPending, state.ReclaimReason) {
			return true, state
		}
		if state.ReclaimPending {
			return false, state
		}
		select {
		case <-ticker.C:
			state = doctorE2ELeaseSnapshotGet(t, gwURL, pin, agent, leaseID)
		case <-timeout.C:
			return false, state
		}
	}
}

func TestDoctorE2ELeaseStateReleased(t *testing.T) {
	t.Parallel()
	releasedAt := int64(1)
	tests := []struct {
		name           string
		releasedAt     *int64
		reclaimPending bool
		reclaimReason  string
		want           bool
	}{
		{name: "released", releasedAt: &releasedAt, want: true},
		{name: "release pending", reclaimPending: true, reclaimReason: "release", want: true},
		{name: "offline release pending", reclaimPending: true, reclaimReason: "release_offline", want: true},
		{name: "other reclaim pending", reclaimPending: true, reclaimReason: "expired", want: false},
		{name: "other reclaim pending with released_at", releasedAt: &releasedAt, reclaimPending: true, reclaimReason: "restart", want: false},
		{name: "release not pending", reclaimReason: "release", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := doctorE2ELeaseStateReleased(tt.releasedAt, tt.reclaimPending, tt.reclaimReason); got != tt.want {
				t.Fatalf("doctorE2ELeaseStateReleased(%v, %t, %q) = %t, want %t",
					tt.releasedAt, tt.reclaimPending, tt.reclaimReason, got, tt.want)
			}
		})
	}
}

func TestDoctorE2EDeviceTestFirstLoop(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "fail-marker") // 不创建：健康与调用都成功
	gwURL, pin, _, agent := doctorE2EStack(t, marker)
	xdg := writeDoctorE2EControlConfig(t, gwURL, pin, agent)

	out, err := doctorE2ERun(t, xdg)
	if err != nil {
		t.Fatalf("doctor exit=%v\n%s", err, out)
	}
	rep := parseDoctorE2EReport(t, out)
	if rep.Test == nil || !rep.Test.OK || rep.Test.Windows == nil || *rep.Test.Windows != 1 {
		t.Fatalf("test result=%+v, want ok with windows=1\n%s", rep.Test, out)
	}
	if rep.Test.LeaseID == "" || rep.Test.Stage != "done" {
		t.Fatalf("stage=%s lease=%q", rep.Test.Stage, rep.Test.LeaseID)
	}
	if rep.Failed != 0 {
		t.Fatalf("failed=%d\n%s", rep.Failed, out)
	}
	if released, state := doctorE2ELeaseReleased(t, gwURL, pin, agent, rep.Test.LeaseID); !released {
		t.Fatalf("lease %s not released on gateway after doctor --test: %+v", rep.Test.LeaseID, state)
	}
}

func TestDoctorE2EHeadlessEchoDeviceTest(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gwCmd := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--tls", "--data-dir", dir)
	addr := startAndWait(t, gwCmd, "listening on ")
	gwURL := "https://" + addr
	pin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "tls-pin", "--data-dir", dir)))
	agRaw := runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent",
		"--user", "u1", "--resources", "linux1:echo",
		"--gateway", gwURL, "--gateway-pin", pin, "--token", admin)
	var agentOut struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(agRaw, &agentOut); err != nil || agentOut.Token == "" {
		t.Fatalf("agent token: %v %s", err, agRaw)
	}
	devRaw := runCLI(t, aruBin, "admin", "device", "add", "--name", "linux1",
		"--gateway", gwURL, "--gateway-pin", pin, "--token", admin)
	var devOut struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(devRaw, &devOut); err != nil || devOut.Token == "" {
		t.Fatalf("device token: %v %s", err, devRaw)
	}
	nodeDir := t.TempDir()
	nd := exec.Command(aruBin, "node", "run",
		"--gateway", gwURL, "--gateway-pin", pin,
		"--device", "linux1", "--token", devOut.Token, "--data-dir", nodeDir, "--enable-echo")
	startAndWait(t, nd, "connected boot_id=")
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		out, err := exec.Command(aruBin, "status", "--gateway", gwURL, "--gateway-pin", pin,
			"--token", admin).CombinedOutput()
		if err == nil && bytes.Contains(out, []byte(`"name":"linux1"`)) &&
			bytes.Contains(out, []byte(`"status":"online"`)) {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}

	xdg := writeDoctorE2EControlConfig(t, gwURL, pin, agentOut.Token)
	cmd := exec.Command(aruBin, "doctor", "--device", "linux1", "--test", "--json")
	cmd.Env = append(os.Environ(), "XDG_CONFIG_HOME="+xdg, "XDG_DATA_HOME="+t.TempDir())
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("doctor exit=%v\n%s", err, out)
	}
	rep := parseDoctorE2EReport(t, out)
	if rep.Test == nil || !rep.Test.OK || rep.Test.Resource != "echo" || rep.Test.Stage != "done" || rep.Test.LeaseID == "" {
		t.Fatalf("test result=%+v, want ok echo probe\n%s", rep.Test, out)
	}
	if rep.Failed != 0 {
		t.Fatalf("failed=%d\n%s", rep.Failed, out)
	}
	if released, state := doctorE2ELeaseReleased(t, gwURL, pin, agentOut.Token, rep.Test.LeaseID); !released {
		t.Fatalf("lease %s not released on gateway after echo doctor --test: %+v", rep.Test.LeaseID, state)
	}
}

func TestDoctorE2EDeviceTestReleasesLeaseOnCallFailure(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "fail-marker")
	gwURL, pin, _, agent := doctorE2EStack(t, marker)
	xdg := writeDoctorE2EControlConfig(t, gwURL, pin, agent)

	// 让假 agent-desktop 从现在起对 list-windows 非零退出，随即跑 doctor：
	// 租约申请成功后调用失败，租约必须被归还。
	if err := os.WriteFile(marker, []byte("fail"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := doctorE2ERun(t, xdg)
	if err == nil {
		t.Fatalf("doctor exit=0, want failure\n%s", out)
	}
	if !bytes.Contains(out, []byte("doctor-check-failed count=1")) {
		t.Fatalf("missing doctor-check-failed count=1\n%s", out)
	}
	rep := parseDoctorE2EReport(t, out)
	if rep.Test == nil || rep.Test.OK {
		t.Fatalf("test result must fail: %+v\n%s", rep.Test, out)
	}
	switch rep.Test.Stage {
	case "call":
		if rep.Test.LeaseID == "" {
			t.Fatalf("stage=call without lease id\n%s", out)
		}
		if released, state := doctorE2ELeaseReleased(t, gwURL, pin, agent, rep.Test.LeaseID); !released {
			t.Fatalf("lease %s not released after failed call: %+v\n%s", rep.Test.LeaseID, state, out)
		}
	case "acquire":
		// 节点的 5 秒健康探测恰好先翻转设备状态时，租约未授予也如实报告；
		// 「申请成功后失败必归还」的时序由 doctor_test.go 注入 hooks 锁死。
	default:
		t.Fatalf("unexpected stage=%q\n%s", rep.Test.Stage, out)
	}
}

// TestDoctorE2ECustomConfigFromInstalledService 锁 #266 的端到端行为：join
// 用 --data-dir 装出自定义目录的 node.json 时，服务定义（生成器真实字节落
// 盘）指向它，doctor 必须读到它并给出 node 角色，不再输出「本机没有控制端
// config.json，也没有节点 node.json」。默认数据目录刻意留空，node.json 只
// 存在于自定义目录，唯一可见途径就是服务定义里的 --config。
func TestDoctorE2ECustomConfigFromInstalledService(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	xdgData := t.TempDir()
	nodeDir := filepath.Join(t.TempDir(), "aru node custom")
	gwURL, pin, _ := startGatewayTLS(t, t.TempDir())
	if err := node.WriteNodeConfig(nodeDir, node.NodeConfigFile{
		Gateway:    gwURL,
		GatewayPin: pin,
		Device:     "mac1",
	}, "aru-node-secret-token"); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(nodeDir, node.NodeConfigFilename)
	spec := node.ServiceSpec{ArUPath: aruBin, ConfigPath: cfgPath, DataDir: nodeDir}
	var def []byte
	var defPath string
	var err error
	switch runtime.GOOS {
	case "darwin":
		defPath = filepath.Join(home, "Library", "LaunchAgents", "com.zlxlabs.aru-node.plist")
		def, err = node.LaunchAgentPlist(spec)
	case "linux":
		defPath = filepath.Join(home, ".config", "systemd", "user", "aru-node.service")
		def, err = node.SystemdUnit(spec)
	default:
		t.Skip("windows 任务定义在任务计划程序里，非 windows 宿主无法落盘；解析已由 node 包单测覆盖")
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(defPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(defPath, def, 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(aruBin, "doctor", "--json")
	cmd.Env = append(os.Environ(),
		"HOME="+home, "XDG_CONFIG_HOME="+t.TempDir(), "XDG_DATA_HOME="+xdgData)
	out, _ := cmd.CombinedOutput()
	rep := parseDoctorE2EReport(t, out)
	found := false
	for _, r := range rep.Roles {
		if r == "node" {
			found = true
		}
	}
	gatewayOK := false
	for _, check := range rep.Checks {
		if check.Name == "node-gateway" && check.Status == "ok" {
			gatewayOK = true
		}
	}
	if !gatewayOK {
		t.Fatalf("node-gateway not ok: %s", out)
	}
	if !found {
		t.Fatalf("roles=%v, want node; output:\n%s", rep.Roles, out)
	}
	if strings.Contains(string(out), "本机没有控制端 config.json") {
		t.Fatalf("onboarding hint must be gone; output:\n%s", out)
	}
	// node-service 检查的下一步命令带解析出的配置路径，证明走的是自定义目录。
	if !strings.Contains(string(out), cfgPath) {
		t.Fatalf("resolved config path %q must appear in report; output:\n%s", cfgPath, out)
	}
}
