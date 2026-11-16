package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/adapter/agentdevice/agentdevicefake"
	"github.com/zlxlabs/agent-remote-use/adapter/agentdevice/decl"
)

// agentdevice 端到端测试：真实 aru 二进制（gateway + node + client CLI）加
// 假上游走通 租约→调用→文件→回收/隔离→审计。假上游按场景回放
// adapter/agentdevice/testdata/0.21.37/ 的原样字节（独立二进制模式，由真实
// 节点进程 spawn；helper 进程模式在此不可用——本包测试二进制的 TestMain
// 每次执行都要 go build），未录制的 argv 形状直接失败并把详情写进
// mismatch.log，由 agentdevicefake.Start 的 t.Cleanup 自检带出。
// 断言全部落在跨边界事实上：假 CLI 实际收到的 argv/env（capture.jsonl）、
// 网关审计落库字节（SQLite calls.params）、文件通道下载字节。

const (
	agentdeviceFakeUdid   = "UDIDTEST0001"
	agentdeviceFakeSerial = "SERIALTEST0001"
	agentShotToken        = "<HOME>/.aru-agentdevice-probe/artifacts/aru-shot-form.png"
	androidShotToken      = "<HOME>/.aru-agentdevice-android-probe/artifacts/emu-settings.png"
)

func agentdeviceRecordingsDir(t *testing.T) string {
	t.Helper()
	abs, err := filepath.Abs("../../adapter/agentdevice/testdata/0.21.37")
	if err != nil {
		t.Fatal(err)
	}
	return abs
}

func agentdevicePinnedDir(t *testing.T, plat string) string {
	t.Helper()
	abs, err := filepath.Abs("../../adapter/agentdevice/testdata/0.21.37-pinned/" + plat)
	if err != nil {
		t.Fatal(err)
	}
	return abs
}

func agentdeviceAndroidDir(t *testing.T, plat string) string {
	t.Helper()
	abs, err := filepath.Abs("../../adapter/agentdevice/testdata/0.21.37-android/" + plat)
	if err != nil {
		t.Fatal(err)
	}
	return abs
}

func buildFakeAgentDevice(t *testing.T, dest string) {
	t.Helper()
	out, err := exec.Command("go", "build", "-o", dest,
		"../../adapter/agentdevice/agentdevicefake/testdata/fakeagentdevice").CombinedOutput()
	if err != nil {
		t.Fatalf("build fake agent-device CLI: %v\n%s", err, out)
	}
}

// startAgentDeviceEnv 起真实网关 + 设备 + 节点（agentdevice.json 指向独立
// 模式假 CLI），场景先只含 --version 一步（节点启动消费）；后续步骤由各
// 测试拿到租约 ID 后用 WriteScenario 补全（步进计数器不归零）。gwDir 是
// 网关数据目录（SQLite 落库位置）。
func startAgentDeviceEnv(t *testing.T) (gwURL, admin, agent, nodeDir, gwDir string, lk agentdevicefake.Layout) {
	t.Helper()
	gwDir = t.TempDir()
	admin = strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", gwDir)))
	if admin == "" {
		t.Fatal("empty admin token")
	}
	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", gwDir)
	gwURL = "http://" + startAndWait(t, gw, "listening on ")
	agent = mustAgentToken(t, gwURL, admin, "u1", "mac1:"+decl.ResourceIOSSim, "")
	devTok := mustDeviceToken(t, gwURL, admin, "mac1")

	nodeDir = t.TempDir()
	fakeBin := filepath.Join(nodeDir, "agent-device-fake")
	buildFakeAgentDevice(t, fakeBin)
	lk = agentdevicefake.Start(t, agentdevicefake.Opts{
		Dir:        nodeDir,
		Recordings: agentdeviceRecordingsDir(t),
		Udid:       agentdeviceFakeUdid,
		StateDir:   filepath.Join(nodeDir, "state"),
		Bin:        fakeBin,
		Steps:      []agentdevicefake.Step{{Dir: "00-version"}},
	})
	cfg, err := json.Marshal(map[string]any{
		"bin": lk.Bin, "state_dir": lk.StateDir, "claims_dir": lk.ClaimsDir,
		"targets": []map[string]string{{
			"resource": decl.ResourceIOSSim, "platform": "ios", "udid": lk.Udid,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nodeDir, "agentdevice.json"), cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	nd := exec.Command(aruBin, "node", "run",
		"--gateway", gwURL, "--token", devTok, "--device", "mac1",
		"--data-dir", nodeDir)
	startAndWait(t, nd, "connected boot_id=")
	waitCLIStatus(t, gwURL, admin, "mac1", "online")
	return gwURL, admin, agent, nodeDir, gwDir, lk
}

func acquireAgentDeviceLease(t *testing.T, gwURL, agent string, extra ...string) string {
	t.Helper()
	return acquireAgentDeviceLeaseOn(t, gwURL, agent, decl.ResourceIOSSim, extra...)
}

func acquireAgentDeviceLeaseOn(t *testing.T, gwURL, agent, resource string, extra ...string) string {
	t.Helper()
	args := append([]string{"lease", "acquire", "--device", "mac1", "--resource", resource,
		"--gateway", gwURL, "--token", agent}, extra...)
	leaseRaw := runCLI(t, aruBin, args...)
	var leaseOut struct {
		LeaseID string `json:"lease_id"`
	}
	if err := json.Unmarshal(leaseRaw, &leaseOut); err != nil || leaseOut.LeaseID == "" {
		t.Fatal(err, string(leaseRaw))
	}
	return leaseOut.LeaseID
}

func agentdeviceCall(t *testing.T, gwURL, agent, leaseID, tool, callID, params string) []byte {
	t.Helper()
	return agentdeviceCallOn(t, gwURL, agent, leaseID, decl.ResourceIOSSim, tool, callID, params)
}

func agentdeviceCallOn(t *testing.T, gwURL, agent, leaseID, resource, tool, callID, params string) []byte {
	t.Helper()
	return runCLI(t, aruBin, "call",
		"--lease", leaseID, "--resource", resource, "--tool", tool,
		"--params", params, "--call-id", callID,
		"--gateway", gwURL, "--token", agent)
}

func pinStep(recordings, dir, recSession, session string) agentdevicefake.Step {
	return agentdevicefake.Step{Dir: dir, Recordings: recordings, Map: mapSession(recSession, session)}
}

// statusQuarantineRow 解析 aru status，返回某资源行的 state 与 detail
// （quarantined 行的 detail 携带节点上抛的错误原文）。
func statusQuarantineRow(t *testing.T, gwURL, admin, resource string) (state, detail string, found bool) {
	t.Helper()
	out, err := exec.Command(aruBin, "status", "--gateway", gwURL, "--token", admin).CombinedOutput()
	if err != nil {
		return "", "", false
	}
	var parsed struct {
		Devices []struct {
			Resources []struct {
				Resource string `json:"resource"`
				State    string `json:"state"`
				Detail   string `json:"detail"`
			} `json:"resources"`
		} `json:"devices"`
	}
	if json.Unmarshal(out, &parsed) != nil {
		return "", "", false
	}
	for _, d := range parsed.Devices {
		for _, r := range d.Resources {
			if r.Resource == resource {
				return r.State, r.Detail, true
			}
		}
	}
	return "", "", false
}

func mapSession(rec string, session string) map[string]string {
	return map[string]string{rec: session}
}

// TestAgentDeviceE2ELeaseCallRelease 经真实入口走通 open→snapshot→press→
// fill→screenshot→release：回收成功、资源回到可再申请；断言假 CLI 实际
// 收到的 argv 里 --session 是 aru-<租约ID>、--udid/--state-dir 是节点配置
// 值；截图经文件通道下载的字节 SHA256 等于假上游写入的字节；调用方传入
// session/udid/state-dir 被拒。改坏节点注入（session/固定 flag）、回收清理
// 序列或文件回传都会让对应断言红。
func TestAgentDeviceE2ELeaseCallRelease(t *testing.T) {
	gwURL, _, agent, _, _, lk := startAgentDeviceEnv(t)

	toolsRaw := runCLI(t, aruBin, "device", "tools", "--device", "mac1", "--resource", decl.ResourceIOSSim,
		"--gateway", gwURL, "--token", agent)
	var toolsOut struct {
		Adapter string `json:"adapter"`
		Tools   []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(toolsRaw, &toolsOut); err != nil {
		t.Fatal(err, string(toolsRaw))
	}
	if toolsOut.Adapter != "agentdevice" || len(toolsOut.Tools) != 11 {
		t.Fatalf("adapter=%s tools=%d body=%s want agentdevice/11", toolsOut.Adapter, len(toolsOut.Tools), toolsRaw)
	}

	leaseID := acquireAgentDeviceLease(t, gwURL, agent)
	session := "aru-" + leaseID
	pinnedIOS := agentdevicePinnedDir(t, "ios")
	agentdevicefake.WriteScenario(t, lk, []agentdevicefake.Step{
		{Dir: "00-version"},
		{Dir: "38-open-probe2", Map: mapSession("aru-probe-2", session)},
		pinStep(pinnedIOS, "01-snapshot-home", "aru-pin-ios-1", session),
		pinStep(pinnedIOS, "02-snapshot-home-again", "aru-pin-ios-1", session),
		pinStep(pinnedIOS, "04-press-pinned-home", "aru-pin-ios-1", session),
		pinStep(pinnedIOS, "14-snapshot-contacts-search", "aru-pin-ios-1", session),
		pinStep(pinnedIOS, "14-snapshot-contacts-search", "aru-pin-ios-1", session),
		pinStep(pinnedIOS, "15-fill-pinned", "aru-pin-ios-1", session),
		{Dir: "13-screenshot-form", Map: mapSession("aru-probe-1", session),
			Subst:     map[string]int{agentShotToken: 1},
			WriteFile: map[string]string{agentShotToken: "files/aru-shot-form.png"}},
		{Dir: "35-close-success", Map: mapSession("aru-probe-1", session)},
		{Dir: "37-device-status-post-close"},
		{Dir: "33-device-status-stale"},
	})

	// 调用方注入被拒（不变式 4）：三种节点注入字段各试一次，假 CLI 一次都
	// 不能被调到（capture 里只有节点启动的 --version 一条）。
	for i, p := range []string{
		`{"ref":"@e13","text":"x","session":"stolen"}`,
		`{"ref":"@e13","text":"x","udid":"evil"}`,
		`{"ref":"@e13","text":"x","serial":"evil"}`,
		`{"ref":"@e13","text":"x","platform":"android"}`,
		`{"ref":"@e13","text":"x","state-dir":"/tmp/evil"}`,
	} {
		out := agentdeviceCall(t, gwURL, agent, leaseID, "fill",
			"c_agentdevice_reject_"+strconv.Itoa(i), p)
		if !bytes.Contains(out, []byte(`"status":"FAILED"`)) || !bytes.Contains(out, []byte("BAD_REQUEST")) {
			t.Fatalf("caller-injected param must be rejected, got %s", out)
		}
	}
	if caps := agentdevicefake.ReadCaptures(t, lk); len(caps) != 1 {
		t.Fatalf("captures=%d want 1 (rejections must not reach the fake CLI)", len(caps))
	}

	callOut := func(raw []byte) (status string) {
		var m struct {
			Status string `json:"status"`
			Error  string `json:"error"`
		}
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err, string(raw))
		}
		if m.Status != "SUCCEEDED" {
			t.Fatalf("status=%s error=%s body=%s", m.Status, m.Error, raw)
		}
		return m.Status
	}
	callOut(agentdeviceCall(t, gwURL, agent, leaseID, "open", "c_agentdevice_open",
		`{"bundle_id":"com.apple.MobileAddressBook"}`))
	callOut(agentdeviceCall(t, gwURL, agent, leaseID, "snapshot", "c_agentdevice_snapshot", `{}`))
	callOut(agentdeviceCall(t, gwURL, agent, leaseID, "press", "c_agentdevice_press", `{"ref":"@e9"}`))
	callOut(agentdeviceCall(t, gwURL, agent, leaseID, "snapshot", "c_agentdevice_snapshot2", `{}`))
	callOut(agentdeviceCall(t, gwURL, agent, leaseID, "fill", "c_agentdevice_fill",
		`{"ref":"@e3","text":"Aru Pin"}`))

	// 截图闭环：结果里的 path 已换成文件 ID，经文件通道取回的字节与假上游
	// 写入（= 录制 PNG）逐字一致（不变式 8）。
	shotRaw := agentdeviceCall(t, gwURL, agent, leaseID, "screenshot", "c_agentdevice_shot", `{}`)
	var shot struct {
		Result struct {
			Data struct {
				Path string `json:"path"`
			} `json:"data"`
		} `json:"result"`
	}
	if err := json.Unmarshal(shotRaw, &shot); err != nil {
		t.Fatal(err, string(shotRaw))
	}
	if shot.Result.Data.Path == "" || strings.HasPrefix(shot.Result.Data.Path, "/") {
		t.Fatalf("screenshot path must be a file ID, got %q (body=%s)", shot.Result.Data.Path, shotRaw)
	}
	dst := filepath.Join(t.TempDir(), "shot.png")
	getRaw := runCLI(t, aruBin, "file", "get", shot.Result.Data.Path, "--out", dst,
		"--gateway", gwURL, "--token", agent)
	var get struct {
		SHA256 string `json:"sha256"`
	}
	if err := json.Unmarshal(getRaw, &get); err != nil {
		t.Fatal(err, string(getRaw))
	}
	downloaded, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	want := agentdevicefake.Recording(t, lk.Recordings, "13-screenshot-form", "files", "aru-shot-form.png")
	sum := sha256.Sum256(want)
	if !bytes.Equal(downloaded, want) || get.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("downloaded screenshot bytes/sha mismatch: len=%d get=%s want sha=%s",
			len(downloaded), get.SHA256, hex.EncodeToString(sum[:]))
	}

	runCLI(t, aruBin, "lease", "release", "--lease", leaseID, "--gateway", gwURL, "--token", agent)
	waitForCondition(t, "reclaim consumed close + both claim views", func() bool {
		return len(agentdevicefake.ReadCaptures(t, lk)) >= 12
	})

	// 跨边界断言：假 CLI 实际收到的 argv 是节点注入值（session=aru-<租约ID>、
	// udid/state-dir 来自 agentdevice.json），env 四个固定值齐备。
	caps := agentdevicefake.ReadCaptures(t, lk)
	openArgv := []string{"open", "com.apple.MobileAddressBook", "--session", session,
		"--udid", lk.Udid, "--json", "--daemon-transport", "socket", "--state-dir", lk.StateDir}
	if !equalArgv(caps[1].Argv, openArgv) {
		t.Fatalf("open argv=%q want %q", caps[1].Argv, openArgv)
	}
	closeArgv := []string{"close", "--session", session, "--udid", lk.Udid,
		"--json", "--daemon-transport", "socket", "--state-dir", lk.StateDir}
	if !equalArgv(caps[9].Argv, closeArgv) {
		t.Fatalf("close argv=%q want %q", caps[9].Argv, closeArgv)
	}
	staleArgv := []string{"device", "status", "--stale", "--udid", lk.Udid, "--json"}
	if !equalArgv(caps[11].Argv, staleArgv) {
		t.Fatalf("stale view argv=%q want %q", caps[11].Argv, staleArgv)
	}
	env := caps[1].Env
	if env["CI"] != "1" || env["AGENT_DEVICE_NO_UPDATE_NOTIFIER"] != "1" ||
		env["AGENT_DEVICE_HOME"] != lk.StateDir || env["AGENT_DEVICE_CLAIMS_DIR"] != lk.ClaimsDir {
		t.Fatalf("fake CLI env=%v want node-configured fixed values", env)
	}

	// 资源回到可用：第二个租约能立即授予（授予谓词只在资源放回后通过）。
	lease2 := acquireAgentDeviceLease(t, gwURL, agent, "--wait", "30s")
	if lease2 == leaseID {
		t.Fatalf("expected a fresh lease, got %s again", lease2)
	}
	session2 := "aru-" + lease2
	agentdevicefake.WriteScenario(t, lk, []agentdevicefake.Step{
		{Dir: "00-version"},
		{Dir: "38-open-probe2", Map: mapSession("aru-probe-2", session)},
		pinStep(pinnedIOS, "01-snapshot-home", "aru-pin-ios-1", session),
		pinStep(pinnedIOS, "02-snapshot-home-again", "aru-pin-ios-1", session),
		pinStep(pinnedIOS, "04-press-pinned-home", "aru-pin-ios-1", session),
		pinStep(pinnedIOS, "14-snapshot-contacts-search", "aru-pin-ios-1", session),
		pinStep(pinnedIOS, "14-snapshot-contacts-search", "aru-pin-ios-1", session),
		pinStep(pinnedIOS, "15-fill-pinned", "aru-pin-ios-1", session),
		{Dir: "13-screenshot-form", Map: mapSession("aru-probe-1", session),
			Subst:     map[string]int{agentShotToken: 1},
			WriteFile: map[string]string{agentShotToken: "files/aru-shot-form.png"}},
		{Dir: "35-close-success", Map: mapSession("aru-probe-1", session)},
		{Dir: "37-device-status-post-close"},
		{Dir: "33-device-status-stale"},
		{Dir: "35-close-success", Map: mapSession("aru-probe-1", session2)},
		{Dir: "37-device-status-post-close"},
		{Dir: "33-device-status-stale"},
	})
	runCLI(t, aruBin, "lease", "release", "--lease", lease2, "--gateway", gwURL, "--token", agent)
	waitForCondition(t, "second reclaim consumed close + both claim views", func() bool {
		return len(agentdevicefake.ReadCaptures(t, lk)) >= 15
	})
	caps = agentdevicefake.ReadCaptures(t, lk)
	close2 := []string{"close", "--session", session2, "--udid", lk.Udid,
		"--json", "--daemon-transport", "socket", "--state-dir", lk.StateDir}
	if !equalArgv(caps[12].Argv, close2) {
		t.Fatalf("second close argv=%q want %q", caps[12].Argv, close2)
	}
}

func equalArgv(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// TestAgentDeviceE2ECleanupClaimRemainsQuarantines 归还时 stale 视图仍有本
// session 的 claim（回放录制 52/53 形状）：回收失败、资源进 quarantined，
// 隔离 detail 含 agentdevice-cleanup-claim-remains；修复故障后
// aru admin device clear 补完清理、资源恢复可再申请。改坏 CleanupSession 的
// 两视图判定（比如以 close rc=0 判成功）会让本测试不再红。
func TestAgentDeviceE2ECleanupClaimRemainsQuarantines(t *testing.T) {
	gwURL, admin, agent, _, _, lk := startAgentDeviceEnv(t)

	leaseID := acquireAgentDeviceLease(t, gwURL, agent)
	session := "aru-" + leaseID
	// 35 关闭成功只是线索；52 默认视图隐藏 stale claim；53 stale 视图仍有
	// 本 session 的 claim → 回收必须失败（不变式 2）。
	agentdevicefake.WriteScenario(t, lk, []agentdevicefake.Step{
		{Dir: "00-version"},
		{Dir: "35-close-success", Map: mapSession("aru-probe-1", session)},
		{Dir: "52-device-status-after-daemon-kill"},
		{Dir: "53-device-status-stale-orphan", Map: mapSession("aru-probe-4", session)},
	})
	runCLI(t, aruBin, "lease", "release", "--lease", leaseID, "--gateway", gwURL, "--token", agent)

	deadline := time.Now().Add(45 * time.Second)
	for {
		state, detail, found := statusQuarantineRow(t, gwURL, admin, decl.ResourceIOSSim)
		if found && state == "quarantined" {
			if !strings.Contains(detail, "agentdevice-cleanup-claim-remains") {
				t.Fatalf("quarantine detail=%q want literal agentdevice-cleanup-claim-remains", detail)
			}
			break
		}
		if time.Now().After(deadline) {
			state, detail, _ := statusQuarantineRow(t, gwURL, admin, decl.ResourceIOSSim)
			t.Fatalf("ios-sim not quarantined after stale-claim reclaim (state=%q detail=%q)", state, detail)
		}
		time.Sleep(300 * time.Millisecond)
	}

	// 修复故障：补一个两视图皆净的清理序列（close + 37 + 33），admin clear
	// 补完回收后资源放回。
	agentdevicefake.WriteScenario(t, lk, []agentdevicefake.Step{
		{Dir: "00-version"},
		{Dir: "35-close-success", Map: mapSession("aru-probe-1", session)},
		{Dir: "52-device-status-after-daemon-kill"},
		{Dir: "53-device-status-stale-orphan", Map: mapSession("aru-probe-4", session)},
		{Dir: "35-close-success", Map: mapSession("aru-probe-1", session)},
		{Dir: "37-device-status-post-close"},
		{Dir: "33-device-status-stale"},
	})
	runCLI(t, aruBin, "admin", "device", "clear", "--name", "mac1", "--gateway", gwURL, "--token", admin)
	waitForCondition(t, "clear consumed the follow-up cleanup sequence", func() bool {
		return len(agentdevicefake.ReadCaptures(t, lk)) >= 7
	})
	// capture 在假 CLI 回放 stdout 之前落盘，早于节点 reclaim_result 与网关
	// clearResourceState；--wait 只排队 BUSY，quarantined 直接 DEVICE_UNAVAILABLE。
	waitForCondition(t, "ios-sim left quarantined after admin clear", func() bool {
		state, _, found := statusQuarantineRow(t, gwURL, admin, decl.ResourceIOSSim)
		return !found || state != "quarantined"
	})
	lease2 := acquireAgentDeviceLease(t, gwURL, agent, "--wait", "30s")
	if lease2 == leaseID {
		t.Fatalf("expected a fresh lease after clear, got %s again", lease2)
	}
	session2 := "aru-" + lease2
	agentdevicefake.WriteScenario(t, lk, []agentdevicefake.Step{
		{Dir: "00-version"},
		{Dir: "35-close-success", Map: mapSession("aru-probe-1", session)},
		{Dir: "52-device-status-after-daemon-kill"},
		{Dir: "53-device-status-stale-orphan", Map: mapSession("aru-probe-4", session)},
		{Dir: "35-close-success", Map: mapSession("aru-probe-1", session)},
		{Dir: "37-device-status-post-close"},
		{Dir: "33-device-status-stale"},
		{Dir: "35-close-success", Map: mapSession("aru-probe-1", session2)},
		{Dir: "37-device-status-post-close"},
		{Dir: "33-device-status-stale"},
	})
	runCLI(t, aruBin, "lease", "release", "--lease", lease2, "--gateway", gwURL, "--token", agent)
	waitForCondition(t, "second lease reclaim completed", func() bool {
		return len(agentdevicefake.ReadCaptures(t, lk)) >= 10
	})
}

// TestAgentDeviceE2EAuditRedactsFillText 经真实网关审计落库字节：fill 的
// text 只出现 HMAC、明文不出现；ref 按声明白名单明文可见（设计不变式 6）。
// 改坏 fill 的 AuditPlainFields（把 text 也放行）或审计白名单逻辑会红。
func TestAgentDeviceE2EAuditRedactsFillText(t *testing.T) {
	gwURL, _, agent, _, gwDir, lk := startAgentDeviceEnv(t)

	leaseID := acquireAgentDeviceLease(t, gwURL, agent)
	session := "aru-" + leaseID
	pinnedIOS := agentdevicePinnedDir(t, "ios")
	agentdevicefake.WriteScenario(t, lk, []agentdevicefake.Step{
		{Dir: "00-version"},
		pinStep(pinnedIOS, "14-snapshot-contacts-search", "aru-pin-ios-1", session),
		pinStep(pinnedIOS, "14-snapshot-contacts-search", "aru-pin-ios-1", session),
		{Dir: "15-fill-pinned", Recordings: pinnedIOS, Map: map[string]string{
			"aru-pin-ios-1": session,
			"Aru Pin":       syntheticAuditSecret,
		}},
		{Dir: "35-close-success", Map: mapSession("aru-probe-1", session)},
		{Dir: "37-device-status-post-close"},
		{Dir: "33-device-status-stale"},
	})
	agentdeviceCall(t, gwURL, agent, leaseID, "snapshot", "c_agentdevice_snap_audit", `{}`)
	agentdeviceCall(t, gwURL, agent, leaseID, "fill", "c_agentdevice_fill_audit",
		`{"ref":"@e3","text":"`+syntheticAuditSecret+`"}`)

	stored := sqliteCallParams(t, gwDir, "c_agentdevice_fill_audit")
	if strings.Contains(stored, syntheticAuditSecret) {
		t.Fatalf("fill text leaked into calls.params: %s", stored)
	}
	if !strings.Contains(stored, `"hmac:`) {
		t.Fatalf("fill text must be stored as HMAC: %s", stored)
	}
	if !strings.Contains(stored, `"ref":"@e3"`) {
		t.Fatalf("ref must stay plaintext per AuditPlainFields: %s", stored)
	}

	runCLI(t, aruBin, "lease", "release", "--lease", leaseID, "--gateway", gwURL, "--token", agent)
	waitForCondition(t, "reclaim completed", func() bool {
		return len(agentdevicefake.ReadCaptures(t, lk)) >= 7
	})
}

// TestAgentDeviceE2EOldResourceNameRejected：资源名 agentdevice 不再被声明，
// 申请该资源被拒。改回声明 Resource:"agentdevice" 会让本测试不再红。
func TestAgentDeviceE2EOldResourceNameRejected(t *testing.T) {
	gwURL, admin, _, _, _, _ := startAgentDeviceEnv(t)
	oldTok := mustAgentToken(t, gwURL, admin, "u-old", "mac1:agentdevice", "")
	runCLIErr(t, "does not provide resource agentdevice",
		"lease", "acquire", "--device", "mac1", "--resource", "agentdevice",
		"--gateway", gwURL, "--token", oldTok)
}

func startAgentDeviceAndroidEmuEnv(t *testing.T) (gwURL, agent, nodeDir string, lk agentdevicefake.Layout) {
	t.Helper()
	gwDir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", gwDir)))
	if admin == "" {
		t.Fatal("empty admin token")
	}
	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", gwDir)
	gwURL = "http://" + startAndWait(t, gw, "listening on ")
	agent = mustAgentToken(t, gwURL, admin, "u1", "mac1:"+decl.ResourceAndroidEmu, "")
	devTok := mustDeviceToken(t, gwURL, admin, "mac1")

	nodeDir = t.TempDir()
	fakeBin := filepath.Join(nodeDir, "agent-device-fake")
	buildFakeAgentDevice(t, fakeBin)
	lk = agentdevicefake.Start(t, agentdevicefake.Opts{
		Dir:        nodeDir,
		Recordings: agentdeviceAndroidDir(t, "emu"),
		Serial:     agentdeviceFakeSerial,
		StateDir:   filepath.Join(nodeDir, "state"),
		Bin:        fakeBin,
		Steps:      []agentdevicefake.Step{{Dir: "00-version"}},
	})
	cfg, err := json.Marshal(map[string]any{
		"bin": lk.Bin, "state_dir": lk.StateDir, "claims_dir": lk.ClaimsDir,
		"targets": []map[string]string{{
			"resource": decl.ResourceAndroidEmu, "platform": "android", "serial": lk.Serial,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nodeDir, "agentdevice.json"), cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	nd := exec.Command(aruBin, "node", "run",
		"--gateway", gwURL, "--token", devTok, "--device", "mac1",
		"--data-dir", nodeDir)
	startAndWait(t, nd, "connected boot_id=")
	waitCLIStatus(t, gwURL, admin, "mac1", "online")
	return gwURL, agent, nodeDir, lk
}

// TestAgentDeviceE2EAndroidEmuLeaseCallRelease 经真实入口租 android-emu
// 走通 open→snapshot→press→snapshot→fill→screenshot→release。press 换屏后
// 必须再 snapshot 才能 fill（身份复核）。改坏 --serial/--platform android
// 注入或漏内部 snapshot 会让假 CLI 形状校验红。
func TestAgentDeviceE2EAndroidEmuLeaseCallRelease(t *testing.T) {
	gwURL, agent, _, lk := startAgentDeviceAndroidEmuEnv(t)
	pinnedEmu := agentdevicePinnedDir(t, "emu")
	leaseID := acquireAgentDeviceLeaseOn(t, gwURL, agent, decl.ResourceAndroidEmu)
	session := "aru-" + leaseID
	agentdevicefake.WriteScenario(t, lk, []agentdevicefake.Step{
		{Dir: "00-version"},
		{Dir: "01-open-settings", Map: mapSession("aru-probe-1", session)},
		pinStep(pinnedEmu, "01-snapshot-home", "aru-pin-emu-1", session),
		pinStep(pinnedEmu, "02-snapshot-home-again", "aru-pin-emu-1", session),
		pinStep(pinnedEmu, "04-press-pinned-home", "aru-pin-emu-1", session),
		pinStep(pinnedEmu, "16-snapshot-search", "aru-pin-emu-1", session),
		pinStep(pinnedEmu, "16-snapshot-search", "aru-pin-emu-1", session),
		pinStep(pinnedEmu, "17-fill-pinned", "aru-pin-emu-1", session),
		{Dir: "04-screenshot-settings", Map: mapSession("aru-probe-1", session),
			Subst:     map[string]int{androidShotToken: 1},
			WriteFile: map[string]string{androidShotToken: "files/emu-settings.png"}},
		{Dir: "35-close-success", Map: mapSession("aru-probe-1", session)},
		{Dir: "37-device-status-post-close"},
		{Dir: "33-device-status-stale"},
	})

	callOut := func(raw []byte) {
		t.Helper()
		var m struct {
			Status string `json:"status"`
			Error  string `json:"error"`
		}
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err, string(raw))
		}
		if m.Status != "SUCCEEDED" {
			t.Fatalf("status=%s error=%s body=%s", m.Status, m.Error, raw)
		}
	}
	res := decl.ResourceAndroidEmu
	callOut(agentdeviceCallOn(t, gwURL, agent, leaseID, res, "open", "c_ad_open",
		`{"bundle_id":"com.android.settings"}`))
	callOut(agentdeviceCallOn(t, gwURL, agent, leaseID, res, "snapshot", "c_ad_snap", `{}`))
	callOut(agentdeviceCallOn(t, gwURL, agent, leaseID, res, "press", "c_ad_press", `{"ref":"@e11"}`))
	callOut(agentdeviceCallOn(t, gwURL, agent, leaseID, res, "snapshot", "c_ad_snap2", `{}`))
	callOut(agentdeviceCallOn(t, gwURL, agent, leaseID, res, "fill", "c_ad_fill",
		`{"ref":"@e2","text":"Aru Pin"}`))
	shotRaw := agentdeviceCallOn(t, gwURL, agent, leaseID, res, "screenshot", "c_ad_shot", `{}`)
	var shot struct {
		Result struct {
			Data struct {
				Path string `json:"path"`
			} `json:"data"`
		} `json:"result"`
	}
	if err := json.Unmarshal(shotRaw, &shot); err != nil {
		t.Fatal(err, string(shotRaw))
	}
	if shot.Result.Data.Path == "" || strings.HasPrefix(shot.Result.Data.Path, "/") {
		t.Fatalf("screenshot path must be a file ID, got %q", shot.Result.Data.Path)
	}
	dst := filepath.Join(t.TempDir(), "shot.png")
	getRaw := runCLI(t, aruBin, "file", "get", shot.Result.Data.Path, "--out", dst,
		"--gateway", gwURL, "--token", agent)
	var get struct {
		SHA256 string `json:"sha256"`
	}
	if err := json.Unmarshal(getRaw, &get); err != nil {
		t.Fatal(err)
	}
	downloaded, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	want := agentdevicefake.Recording(t, lk.Recordings, "04-screenshot-settings", "files", "emu-settings.png")
	sum := sha256.Sum256(want)
	if !bytes.Equal(downloaded, want) || get.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("downloaded screenshot bytes/sha mismatch: len=%d get=%s", len(downloaded), get.SHA256)
	}

	runCLI(t, aruBin, "lease", "release", "--lease", leaseID, "--gateway", gwURL, "--token", agent)
	waitForCondition(t, "android-emu reclaim consumed close + both claim views", func() bool {
		return len(agentdevicefake.ReadCaptures(t, lk)) >= 12
	})
	caps := agentdevicefake.ReadCaptures(t, lk)
	openArgv := []string{"open", "com.android.settings",
		"--session", session, "--serial", lk.Serial, "--platform", "android",
		"--json", "--daemon-transport", "socket", "--state-dir", lk.StateDir,
		"--timeout", "180000"}
	if !equalArgv(caps[1].Argv, openArgv) {
		t.Fatalf("open argv=%q want %q", caps[1].Argv, openArgv)
	}
	if slicesContainsArgv(caps[1].Argv, "--udid") {
		t.Fatalf("android open argv has --udid: %q", caps[1].Argv)
	}
	closeArgv := []string{"close", "--session", session, "--serial", lk.Serial, "--platform", "android",
		"--json", "--daemon-transport", "socket", "--state-dir", lk.StateDir}
	if !equalArgv(caps[9].Argv, closeArgv) {
		t.Fatalf("close argv=%q want %q", caps[9].Argv, closeArgv)
	}
	staleArgv := []string{"device", "status", "--stale", "--serial", lk.Serial, "--json"}
	if !equalArgv(caps[11].Argv, staleArgv) {
		t.Fatalf("stale view argv=%q want %q", caps[11].Argv, staleArgv)
	}
}

func slicesContainsArgv(argv []string, flag string) bool {
	for _, a := range argv {
		if a == flag {
			return true
		}
	}
	return false
}
