package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/client"
	"github.com/zlxlabs/agent-remote-use/node"
)

func TestResolveNodeTokenPriority(t *testing.T) {
	cases := []struct {
		name      string
		flagToken string
		envToken  string
		want      string
	}{
		{name: "flag wins", flagToken: "flag-secret", envToken: "env-secret", want: "flag-secret"},
		{name: "environment fallback", envToken: "env-secret", want: "env-secret"},
		{name: "missing", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveNodeToken(tc.flagToken, tc.envToken); got != tc.want {
				t.Fatalf("resolved token = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestNodeRunUsesARUToken(t *testing.T) {
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", dir)
	gwURL := "http://" + startAndWait(t, gw, "listening on ")
	deviceName := "env-token-device"
	device := tokenJSON(t, runCLI(t, aruBin, "admin", "device", "add", "--name", deviceName, "--gateway", gwURL, "--token", admin))

	t.Setenv("ARU_TOKEN", device.Token)
	nodeDir := t.TempDir()
	nd := exec.Command(aruBin, "node", "run", "--gateway", gwURL, "--device", deviceName, "--data-dir", nodeDir, "--enable-echo")
	startAndWait(t, nd, "connected boot_id=")
	waitCLIStatus(t, gwURL, admin, deviceName, "online")
}

func TestRunNodeRequiresExplicitOrEnvironmentToken(t *testing.T) {
	t.Setenv("ARU_TOKEN", "")
	got := runNode([]string{"run", "--gateway", "http://127.0.0.1:1", "--device", "synthetic-device"})
	if got != 2 {
		t.Fatalf("exit code = %d, want 2 for missing token", got)
	}
}

func TestE2EJoinAllowExecWritesNodeConfigBytes(t *testing.T) {
	gwURL, pin, admin, _, _, pairingID, secret, _ := setupJoinGateway(t, "join-exec-device")
	invite := mustInvite(t, client.Invite{Addrs: []string{gwURL}, Pin: pin, PairingID: pairingID, Secret: secret})
	nodeDir := t.TempDir()
	joinPath := t.TempDir()
	jp := startJoin(t, invite, "--data-dir", nodeDir, "--device-name", "join-exec-device", "--allow-exec", "--env-path", joinPath, "--no-service")
	jp.waitLine(t, "等待控制端批准", 30*time.Second)
	runCLI(t, aruBin, "admin", "pairing", "approve", "--pairing-id", pairingID, "--resources", "echo",
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	if err := jp.waitExit(t, 30*time.Second); err != nil {
		t.Fatalf("join exit: %v\n%s", err, jp.output())
	}
	raw, err := os.ReadFile(filepath.Join(nodeDir, node.NodeConfigFilename))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "\"allow_exec\": true") || !strings.Contains(string(raw), `"path": "`+joinPath+`"`) {
		t.Fatalf("join node.json bytes = %s, want allow_exec=true and path=%q", raw, joinPath)
	}
	var cfg node.NodeConfigFile
	if err := json.Unmarshal(raw, &cfg); err != nil || !cfg.AllowExec || cfg.Path != joinPath {
		t.Fatalf("join node config allow_exec=%t path=%q err=%v: %s", cfg.AllowExec, cfg.Path, err, raw)
	}
	nodeCmd := exec.Command(aruBin, "node", "run", "--config", filepath.Join(nodeDir, node.NodeConfigFilename))
	startAndWait(t, nodeCmd, "connected boot_id=")
}

func TestNodeRunConfigPathFindsShebangInterpreter(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("/usr/bin/env shebang lookup is not available on Windows")
	}
	interpreterDir := t.TempDir()
	interpreter := filepath.Join(interpreterDir, "fakeinterp")
	if err := os.WriteFile(interpreter, []byte("#!/bin/sh\nprintf '%s\\n' shebang-env-path-ok\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(t.TempDir(), "fake-cli")
	if err := os.WriteFile(script, []byte("#!/usr/bin/env fakeinterp\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name       string
		configPath string
		wantOutput string
		wantCode   int
		missing    bool
	}{
		{"configured path", interpreterDir, "shebang-env-path-ok", 0, false},
		{"legacy config inherits missing interpreter", "", "", 127, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PATH", "")
			configDir := t.TempDir()
			if err := node.WriteNodeConfig(configDir, node.NodeConfigFile{
				Gateway: "https://gateway.invalid", GatewayPin: "sha256:" + strings.Repeat("ab", 32),
				Device: "path-test", Path: tc.configPath,
			}, "token"); err != nil {
				t.Fatal(err)
			}
			cfg, err := node.ReadNodeConfig(filepath.Join(configDir, node.NodeConfigFilename))
			if err != nil {
				t.Fatal(err)
			}
			if err := node.ApplyNodeConfigPath(cfg); err != nil {
				t.Fatal(err)
			}
			out, runErr := exec.Command(script).CombinedOutput()
			code := 0
			if runErr != nil {
				exitErr, ok := runErr.(*exec.ExitError)
				if !ok {
					t.Fatalf("run shebang script: %v (%s)", runErr, out)
				}
				code = exitErr.ExitCode()
			}
			if code != tc.wantCode {
				t.Fatalf("script exit=%d, want %d (output=%q err=%v)", code, tc.wantCode, out, runErr)
			}
			if tc.missing {
				if !strings.Contains(string(out), "fakeinterp") || strings.Contains(string(out), "shebang-env-path-ok") {
					t.Fatalf("missing-interpreter output=%q, want fakeinterp lookup failure", out)
				}
			} else if strings.TrimSpace(string(out)) != tc.wantOutput {
				t.Fatalf("script output=%q, want %q", out, tc.wantOutput)
			}
		})
	}
}

func TestE2ENodeRunConfigAllowExecControlsAdapter(t *testing.T) {
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gwURL, pin, _ := startGatewayTLSCaptured(t, dir)
	t.Setenv("ARU_GATEWAY_PIN", pin)
	const enabledDevice = "config-exec-enabled"
	const disabledDevice = "config-exec-disabled"
	agentRaw := runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "u-config",
		"--resources", enabledDevice+":desktop:agent-desktop,"+enabledDevice+":exec,"+
			disabledDevice+":desktop:agent-desktop,"+disabledDevice+":exec", "--capabilities", "exec",
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	var agentOut struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(agentRaw, &agentOut); err != nil || agentOut.Token == "" {
		t.Fatalf("agent token: %v", err)
	}
	agent := agentOut.Token
	for _, tc := range []struct {
		device string
		allow  bool
	}{
		{device: enabledDevice, allow: true},
		{device: disabledDevice, allow: false},
	} {
		t.Run(tc.device, func(t *testing.T) {
			tokenRaw := runCLI(t, aruBin, "admin", "device", "add", "--name", tc.device,
				"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
			var deviceOut struct {
				Token string `json:"token"`
			}
			if err := json.Unmarshal(tokenRaw, &deviceOut); err != nil || deviceOut.Token == "" {
				t.Fatalf("device token: %v", err)
			}
			nodeDir := t.TempDir()
			if err := node.WriteNodeConfig(nodeDir, node.NodeConfigFile{
				Gateway: gwURL, GatewayPin: pin, Device: tc.device, AllowExec: tc.allow,
				DesktopBin: fakeDesktopBin(t),
			}, deviceOut.Token); err != nil {
				t.Fatal(err)
			}
			cmdArgs := []string{"node", "run", "--config", filepath.Join(nodeDir, node.NodeConfigFilename)}
			// false 设备显式给出与配置目录相等的 --data-dir，锁定同路径放行。
			if !tc.allow {
				cmdArgs = append(cmdArgs, "--data-dir", nodeDir)
			}
			cmd := exec.Command(aruBin, cmdArgs...)
			startAndWait(t, cmd, "connected boot_id=")
			waitCLIStatus(t, gwURL, admin, tc.device, "online")
			out, err := captureCLI(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", tc.device, "--desktop", "--resource", "exec",
				"--gateway", gwURL, "--token", agent, "--gateway-pin", pin)
			if tc.allow {
				var lease struct {
					LeaseID string `json:"lease"`
				}
				if err != nil || json.Unmarshal(out, &lease) != nil || lease.LeaseID == "" {
					t.Fatalf("exec adapter not registered from node.json: err=%v output=%s", err, out)
				}
				callRaw := runCLI(t, aruBin, "exec", "--lease", lease.LeaseID, "--gateway", gwURL, "--token", agent,
					"--gateway-pin", pin, "--", "/bin/echo", "node-config-data-dir-ok")
				var call struct {
					Status string `json:"status"`
					Result struct {
						ExitCode int    `json:"exit_code"`
						Stdout   string `json:"stdout"`
					} `json:"result"`
				}
				if err := json.Unmarshal(callRaw, &call); err != nil || call.Status != "SUCCEEDED" ||
					call.Result.ExitCode != 0 || strings.TrimSpace(call.Result.Stdout) != "node-config-data-dir-ok" {
					t.Fatalf("exec call from node.json data dir: status=%s result=%+v err=%v output=%s", call.Status, call.Result, err, callRaw)
				}
				runCLI(t, aruBin, "lease", "release", "--lease", lease.LeaseID, "--gateway", gwURL, "--token", agent, "--gateway-pin", pin)
				return
			}
			if err == nil || !strings.Contains(string(out), "DEVICE_UNAVAILABLE") {
				t.Fatalf("exec adapter registered despite allow_exec=false: err=%v output=%s", err, out)
			}
		})
	}
}

func TestE2ENodeRunConfigDataDirConflict(t *testing.T) {
	nodeDir := t.TempDir()
	if err := node.WriteNodeConfig(nodeDir, node.NodeConfigFile{
		Gateway: "http://127.0.0.1:1", GatewayPin: "sha256:" + strings.Repeat("ab", 32), Device: "data-dir-conflict",
	}, "config-token"); err != nil {
		t.Fatal(err)
	}
	out := runExpectFail(t, aruBin, "node", "run", "--config", filepath.Join(nodeDir, node.NodeConfigFilename),
		"--data-dir", t.TempDir())
	if !strings.Contains(string(out), "--data-dir") || !strings.Contains(string(out), "conflicts with --config data directory") {
		t.Fatalf("output = %s, want data-dir conflict", out)
	}
}

func TestE2ENodeRunConfigAllowExecConflict(t *testing.T) {
	dir := t.TempDir()
	if err := node.WriteNodeConfig(dir, node.NodeConfigFile{
		Gateway: "http://127.0.0.1:1", GatewayPin: "sha256:" + strings.Repeat("ab", 32), Device: "conflict-device",
	}, "config-token"); err != nil {
		t.Fatal(err)
	}
	out := runExpectFail(t, aruBin, "node", "run", "--config", filepath.Join(dir, node.NodeConfigFilename), "--allow-exec")
	if !strings.Contains(string(out), "--allow-exec") || !strings.Contains(string(out), "conflicts with") {
		t.Fatalf("output = %s, want allow-exec conflict", out)
	}
}

// #313：join --preset full 展开 allow_exec 与 allow_fs 写进 node.json；
// 缺省 ui 不改变零值。改坏 preset 展开或写入会红。
func TestE2EJoinPresetFullWritesNodeConfigBytes(t *testing.T) {
	gwURL, pin, admin, _, _, pairingID, secret, _ := setupJoinGateway(t, "join-preset-device")
	invite := mustInvite(t, client.Invite{Addrs: []string{gwURL}, Pin: pin, PairingID: pairingID, Secret: secret})
	nodeDir := t.TempDir()
	joinPath := t.TempDir()
	jp := startJoin(t, invite, "--data-dir", nodeDir, "--device-name", "join-preset-device", "--preset", "full", "--env-path", joinPath, "--no-service")
	jp.waitLine(t, "等待控制端批准", 30*time.Second)
	runCLI(t, aruBin, "admin", "pairing", "approve", "--pairing-id", pairingID, "--resources", "echo",
		"--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	if err := jp.waitExit(t, 30*time.Second); err != nil {
		t.Fatalf("join exit: %v\n%s", err, jp.output())
	}
	raw, err := os.ReadFile(filepath.Join(nodeDir, node.NodeConfigFilename))
	if err != nil {
		t.Fatal(err)
	}
	var cfg node.NodeConfigFile
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err, string(raw))
	}
	if !cfg.AllowExec || !cfg.AllowFS {
		t.Fatalf("join --preset full must enable allow_exec and allow_fs, got %+v (%s)", cfg, raw)
	}
}

// #313：--preset 非法值直接拒绝（不静默回落 ui）。改坏 preset 校验会红。
func TestNodeRunPresetInvalidRejected(t *testing.T) {
	out, err := captureCLI(t, aruBin, "node", "run", "--preset", "super",
		"--gateway", "http://127.0.0.1:1", "--token", "t", "--device", "preset-bad")
	if err == nil || !strings.Contains(string(out), "--preset must be ui or full") {
		t.Fatalf("invalid preset: err=%v output=%s", err, out)
	}
}

// #313：node run --preset full 无 --allow-exec 时仍注册 exec 适配器并完成
// 真实调用（ui 默认不变由其它用例锁定）。改坏 preset 展开、适配器挂载或
// 调用管线都会红。
func TestE2ENodeRunPresetFullEnablesExec(t *testing.T) {
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gw := exec.Command(aruBin, "gateway", "run", "--listen", "127.0.0.1:0", "--data-dir", dir)
	gwURL := "http://" + startAndWait(t, gw, "listening on ")
	agent := mustAgentToken(t, gwURL, admin, "u1", "mac1:exec", "exec")
	devTok := mustDeviceToken(t, gwURL, admin, "mac1")

	nodeDir := t.TempDir()
	nd := exec.Command(aruBin, "node", "run", "--gateway", gwURL, "--token", devTok,
		"--device", "mac1", "--data-dir", nodeDir, "--preset", "full")
	startAndWait(t, nd, "connected boot_id=")
	waitCLIStatus(t, gwURL, admin, "mac1", "online")

	raw := runCLI(t, aruBin, "lease", "acquire", "--holder", "aru-test", "--device", "mac1",
		"--resource", "exec", "--gateway", gwURL, "--token", agent)
	var l struct {
		LeaseID string `json:"lease"`
	}
	if err := json.Unmarshal(raw, &l); err != nil || l.LeaseID == "" {
		t.Fatalf("exec-only lease acquire: %v output=%s", err, raw)
	}
	callRaw := runCLI(t, aruBin, "exec", "--lease", l.LeaseID, "--gateway", gwURL, "--token", agent, "--",
		"/bin/echo", "preset-full-ok")
	var call struct {
		Status string `json:"status"`
		Result struct {
			ExitCode int    `json:"exit_code"`
			Stdout   string `json:"stdout"`
		} `json:"result"`
	}
	if err := json.Unmarshal(callRaw, &call); err != nil || call.Status != "SUCCEEDED" ||
		call.Result.ExitCode != 0 || strings.TrimSpace(call.Result.Stdout) != "preset-full-ok" {
		t.Fatalf("exec call with --preset full: status=%s result=%+v err=%v output=%s", call.Status, call.Result, err, callRaw)
	}
}

// #313：--preset full 不自动升级旧 node.json——配置里 allow_exec=false 时
// 与 full 展开冲突报错。改坏 preset 与 --config 合并的冲突检测会红。
func TestE2ENodeRunPresetFullConfigConflict(t *testing.T) {
	nodeDir := t.TempDir()
	if err := node.WriteNodeConfig(nodeDir, node.NodeConfigFile{
		Gateway: "http://127.0.0.1:1", GatewayPin: "sha256:" + strings.Repeat("ab", 32), Device: "preset-conflict",
	}, "config-token"); err != nil {
		t.Fatal(err)
	}
	out := runExpectFail(t, aruBin, "node", "run", "--config", filepath.Join(nodeDir, node.NodeConfigFilename), "--preset", "full")
	if !strings.Contains(string(out), "--allow-exec") || !strings.Contains(string(out), "conflicts with") {
		t.Fatalf("output = %s, want allow-exec conflict from --preset full", out)
	}
}
