package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/zlxlabs/agent-remote-use/client"
	"github.com/zlxlabs/agent-remote-use/internal/testfake"
)

// 本文件验证契约 m1-contract.md §4 的端到端行为：Agent 侧不带任何
// --gateway / --token / ARU_* 环境变量，仅凭 config.json + token_file
// 经 TLS pin 连上网关；坏配置 fail fast 且请求从未发出。解析单元测试
// 在 client/config_test.go；本文件走真实入口（TestMain 的 aruBin）。

// writeAgentConfig 写出 §4 配置目录并返回其路径（用作 XDG_CONFIG_HOME）。
// mode 传 0 取 0600 默认。
func writeAgentConfig(t *testing.T, gwURL, pin, token string, cfgMode, tokenMode os.FileMode) string {
	t.Helper()
	xdg := t.TempDir()
	dir := filepath.Join(xdg, "aru")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := map[string]string{"gateway": gwURL, "gateway_pin": pin, "token_file": "agent.token"}
	b, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if cfgMode == 0 {
		cfgMode = 0o600
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), b, cfgMode); err != nil {
		t.Fatal(err)
	}
	if tokenMode == 0 {
		tokenMode = 0o600
	}
	if err := os.WriteFile(filepath.Join(dir, "agent.token"), []byte(token), tokenMode); err != nil {
		t.Fatal(err)
	}
	return xdg
}

// runARUCleanEnv 以白名单环境跑 aru 子进程：只有 XDG_CONFIG_HOME / HOME /
// PATH，绝不继承测试进程的其余变量——「不带任何 ARU_* 环境变量」的验收
// 口径由构造保证，不靠碰运气。返回 CombinedOutput 与退出错误。
func runARUCleanEnv(t *testing.T, xdg string, args ...string) ([]byte, error) {
	t.Helper()
	cmd := exec.Command(aruBin, args...)
	cmd.Env = []string{
		"XDG_CONFIG_HOME=" + xdg,
		"HOME=" + t.TempDir(),
		"PATH=" + os.Getenv("PATH"),
	}
	out, err := cmd.CombinedOutput()
	return out, err
}

// mustRunCleanEnv 同上，但要求成功并返回输出。
func mustRunCleanEnv(t *testing.T, xdg string, args ...string) []byte {
	t.Helper()
	out, err := runARUCleanEnv(t, xdg, args...)
	if err != nil {
		t.Fatalf("%s failed: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

func TestE2EStatusMissingConnectionConfig(t *testing.T) {
	for _, tc := range []struct {
		name, gateway string
		wantGateway   bool
	}{
		{name: "both missing", wantGateway: true},
		{name: "token missing", gateway: "https://example.invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			cmd := exec.Command(aruBin, "status")
			cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), "ARU_GATEWAY=" + tc.gateway}
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			err := cmd.Run()
			if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 1 {
				t.Fatalf("exit = %v, want 1", err)
			}
			for _, want := range []string{"ARU_TOKEN", "--token", filepath.Join(home, ".config", "aru", "config.json")} {
				if !strings.Contains(stderr.String(), want) {
					t.Errorf("stderr %q missing %q", stderr.String(), want)
				}
			}
			if got := strings.Contains(stderr.String(), "ARU_GATEWAY"); got != tc.wantGateway {
				t.Errorf("stderr %q mentions ARU_GATEWAY = %v, want %v", stderr.String(), got, tc.wantGateway)
			}
			if got := strings.Contains(stderr.String(), "--gateway"); got != tc.wantGateway {
				t.Errorf("stderr %q mentions --gateway = %v, want %v", stderr.String(), got, tc.wantGateway)
			}
		})
	}
	t.Run("watch requires terminal", func(t *testing.T) {
		cmd := exec.Command(aruBin, "status", "--watch")
		cmd.Env = []string{"HOME=" + t.TempDir(), "PATH=" + os.Getenv("PATH")}
		var stderr bytes.Buffer
		cmd.Stdout = &bytes.Buffer{}
		cmd.Stderr = &stderr
		err := cmd.Run()
		if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 2 || !strings.Contains(stderr.String(), "--watch requires a terminal stdout") || strings.Contains(stderr.String(), "client-config-missing") {
			t.Fatalf("watch exit %v, stderr %q", err, stderr.String())
		}
	})
	t.Run("mcp lists tools without config", func(t *testing.T) {
		home := t.TempDir()
		cmd := exec.Command(aruBin, "mcp")
		cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}
		cmd.Stdin = strings.NewReader("{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"initialize\",\"params\":{\"protocolVersion\":\"2024-11-05\",\"capabilities\":{},\"clientInfo\":{\"name\":\"test\",\"version\":\"0\"}}}\n{\"jsonrpc\":\"2.0\",\"method\":\"notifications/initialized\"}\n{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"tools/list\"}\n{\"jsonrpc\":\"2.0\",\"id\":3,\"method\":\"tools/call\",\"params\":{\"name\":\"device_status\",\"arguments\":{}}}\n")
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("mcp exit %v, stderr %q", err, stderr.String())
		}
		if !strings.Contains(stdout.String(), `"name":"device_status"`) {
			t.Fatalf("tool list missing device_status: %q", stdout.String())
		}
		lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
		if len(lines) != 3 {
			t.Fatalf("expected three MCP responses, got %q", stdout.String())
		}
		var call struct {
			ID     int `json:"id"`
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if err := json.Unmarshal([]byte(lines[2]), &call); err != nil || call.ID != 3 || !call.Result.IsError || len(call.Result.Content) != 1 {
			t.Fatalf("invalid tools/call response %q: %v", lines[2], err)
		}
		for _, want := range []string{"client-config-missing", "--gateway", "ARU_GATEWAY", "--token", "ARU_TOKEN", filepath.Join(home, ".config", "aru", "config.json")} {
			if !strings.Contains(call.Result.Content[0].Text, want) {
				t.Errorf("mcp call response missing %q: %s", want, call.Result.Content[0].Text)
			}
		}
	})
	t.Run("pin and missing gateway", func(t *testing.T) {
		home := t.TempDir()
		cmd := exec.Command(aruBin, "lease", "acquire", "--holder", "test", "--device", "test-device", "--desktop")
		cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), "ARU_TOKEN=private-test-token", "ARU_GATEWAY_PIN=sha256:" + strings.Repeat("ab", 32)}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err == nil {
			t.Fatal("expected missing gateway")
		}
		for _, want := range []string{"client-config-missing", "--gateway", "ARU_GATEWAY", filepath.Join(home, ".config", "aru", "config.json")} {
			if !strings.Contains(stderr.String(), want) {
				t.Errorf("stderr missing %q: %s", want, stderr.String())
			}
		}
		for _, unwanted := range []string{"ARU_TOKEN", "--token", "private-test-token"} {
			if strings.Contains(stderr.String(), unwanted) {
				t.Errorf("stderr includes %q: %s", unwanted, stderr.String())
			}
		}
	})
	t.Run("windows path selection", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			xdg, app bool
			selected string
		}{
			{"neither", false, false, "home"},
			{"appdata", false, true, "app"},
			{"xdg", true, false, "xdg"},
			{"both", true, true, "xdg"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				root := t.TempDir()
				home, app, xdg := filepath.Join(root, "home"), filepath.Join(root, "app"), filepath.Join(root, "xdg")
				t.Setenv("HOME", home)
				t.Setenv("APPDATA", "")
				t.Setenv("XDG_CONFIG_HOME", "")
				t.Setenv("PATH", t.TempDir())
				if tc.app {
					t.Setenv("APPDATA", app)
				}
				if tc.xdg {
					t.Setenv("XDG_CONFIG_HOME", xdg)
				}
				paths := map[string]string{"home": filepath.Join(home, ".config", "aru", "config.json"), "app": filepath.Join(app, "aru", "config.json"), "xdg": filepath.Join(xdg, "aru", "config.json")}
				for name, path := range paths {
					if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path, []byte(`{"marker_`+name+`":true}`), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				want := paths[tc.selected]
				path, err := client.ConfigFilePathFor("windows", os.Getenv, os.UserHomeDir)
				if err != nil || path != want {
					t.Fatalf("client path = %q, %v; want %q", path, err, want)
				}
				deps := newDoctorDeps()
				deps.goos = "windows"
				_, err = runDoctorReport(deps, doctorOptions{})
				if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "marker_"+tc.selected) {
					t.Fatalf("doctor error = %v", err)
				}
				if err := os.Remove(want); err != nil {
					t.Fatal(err)
				}
				var code int
				out := captureUpStderr(t, func() { code = runMCPInstallFor(nil, "windows") })
				if code != 1 || !strings.Contains(out, want) || !strings.Contains(out, "#independent-client-configuration-and-tls-pin") || strings.Contains(out, "aru up") {
					t.Fatalf("mcp install = %d, %q", code, out)
				}
			})
		}
	})
}

// TestE2EConfigFileOnlyStatusOverTLS 行为验收 1：只写 config.json +
// token_file（均 0600），不设任何标志与环境变量，`aru status` 经 pin
// 连上 `gateway run --tls` 成功。
func TestE2EConfigFileOnlyStatusOverTLS(t *testing.T) {
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gwURL, pin, _ := startGatewayTLS(t, dir)

	agentRaw := runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "u1",
		"--resources", "mac1:echo", "--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	var agentOut struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(agentRaw, &agentOut); err != nil || agentOut.Token == "" {
		t.Fatal(err, string(agentRaw))
	}

	xdg := writeAgentConfig(t, gwURL, pin, agentOut.Token, 0o600, 0o600)
	out := mustRunCleanEnv(t, xdg, "status")
	var parsed map[string]any
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("status output is not JSON: %v\n%s", err, out)
	}
	if _, ok := parsed["devices"]; !ok {
		t.Fatalf("status output missing devices: %s", out)
	}
}

// TestE2EConfigFileWrongTokenUnauthorized E2E-Assertion 的服务端侧验证：
// token_file 换成网关不认识的令牌后 status 失败且错误含 UNAUTHORIZED
// ——该错误码只有网关能产出，证明网关实际收到并用 config 指定的令牌
// 做了鉴权；客户端本地报错（如坏配置）不会产生它。
func TestE2EConfigFileWrongTokenUnauthorized(t *testing.T) {
	dir := t.TempDir()
	runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)
	gwURL, pin, _ := startGatewayTLS(t, dir)

	xdg := writeAgentConfig(t, gwURL, pin, "tok-no-such-agent", 0o600, 0o600)
	out, err := runARUCleanEnv(t, xdg, "status")
	if err == nil {
		t.Fatalf("status with unknown token must fail, got: %s", out)
	}
	mustContain(t, out, "UNAUTHORIZED")
}

// TestE2EConfigFileBadConfigNoRequest 行为验收 3：权限过宽 / 未知字段
// （含令牌本体字段）/ 格式错误一律 fail fast，错误码或原因出现在输出里，
// 且对端（错误身份 TLS 服务端）一个 HTTP 请求都没收到——请求从未发出。
func TestE2EConfigFileBadConfigNoRequest(t *testing.T) {
	badURL, hits := startWrongIdentityServer(t)
	pin := identityPin(t)

	tests := []struct {
		name      string
		cfgMutate func(cfg map[string]string)
		cfgMode   os.FileMode
		token     string
		tokenMode os.FileMode
		wantErr   string
	}{
		{
			name:    "config mode too open",
			cfgMode: 0o644,
			token:   "tok-1",
			wantErr: "config-file-mode-too-open",
		},
		{
			name:      "token file mode too open",
			token:     "tok-2",
			tokenMode: 0o644,
			wantErr:   "config-file-mode-too-open",
		},
		{
			// 令牌本体不进 config.json：作为未知字段被拒。
			name: "token body field rejected",
			cfgMutate: func(cfg map[string]string) {
				cfg["token"] = "tok-body"
			},
			token:   "tok-3",
			wantErr: "unknown field",
		},
		{
			name: "unknown field rejected",
			cfgMutate: func(cfg map[string]string) {
				cfg["extra"] = "1"
			},
			token:   "tok-4",
			wantErr: "unknown field",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			xdg := t.TempDir()
			cfgDir := filepath.Join(xdg, "aru")
			if err := os.MkdirAll(cfgDir, 0o700); err != nil {
				t.Fatal(err)
			}
			cfg := map[string]string{
				"gateway":     badURL,
				"gateway_pin": pin,
				"token_file":  "agent.token",
			}
			if tc.cfgMutate != nil {
				tc.cfgMutate(cfg)
			}
			b, err := json.Marshal(cfg)
			if err != nil {
				t.Fatal(err)
			}
			mode := tc.cfgMode
			if mode == 0 {
				mode = 0o600
			}
			if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), b, mode); err != nil {
				t.Fatal(err)
			}
			tokenMode := tc.tokenMode
			if tokenMode == 0 {
				tokenMode = 0o600
			}
			if err := os.WriteFile(filepath.Join(cfgDir, "agent.token"), []byte(tc.token), tokenMode); err != nil {
				t.Fatal(err)
			}

			out, rerr := runARUCleanEnv(t, xdg, "status")
			if rerr == nil {
				t.Fatalf("bad config must fail, got: %s", out)
			}
			mustContain(t, out, tc.wantErr)
		})
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("wrong-identity server received %d HTTP requests, want 0 (bad config must fail before any request)", got)
	}
}

// TestE2EConfigFileMalformedJSON JSON 完全不可解析时同样 fail fast。
func TestE2EConfigFileMalformedJSON(t *testing.T) {
	xdg := t.TempDir()
	cfgDir := filepath.Join(xdg, "aru")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.json"), []byte(`{"gateway": `), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := runARUCleanEnv(t, xdg, "status")
	if err == nil {
		t.Fatalf("malformed config must fail, got: %s", out)
	}
	mustContain(t, out, "invalid")
}

// TestE2EConfigFileMCPSharedResolution 验收 4 的端到端一半：`aru mcp`
// 子进程同样只凭 config.json（干净 env，无 ARU_*、无标志）完成工具调用，
// device_status 经 pin 打到真网关。与 client/mcp_test.go 的
// TestMCPEnvFromResolveConnCarriesConfigToken 合锁「CLI 与 MCP 同一解析」。
func TestE2EConfigFileMCPSharedResolution(t *testing.T) {
	testfake.ExecHelper()
	dir := t.TempDir()
	admin := strings.TrimSpace(string(runCLI(t, aruBin, "gateway", "init", "--data-dir", dir)))
	gwURL, pin, _ := startGatewayTLS(t, dir)

	agentRaw := runCLI(t, aruBin, "admin", "token", "create", "--kind", "agent", "--user", "u1",
		"--resources", "mac1:echo", "--gateway", gwURL, "--token", admin, "--gateway-pin", pin)
	var agentOut struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(agentRaw, &agentOut); err != nil || agentOut.Token == "" {
		t.Fatal(err, string(agentRaw))
	}

	xdg := writeAgentConfig(t, gwURL, pin, agentOut.Token, 0o600, 0o600)

	cmd := exec.Command(aruBin, "mcp")
	cmd.Env = []string{
		"XDG_CONFIG_HOME=" + xdg,
		"HOME=" + t.TempDir(),
		"PATH=" + os.Getenv("PATH"),
	}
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
		_ = stdin.Close()
		if cmd.Process != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_, _ = cmd.Process.Wait()
		}
	})
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	mcp := &mcpClient{stdin: stdin, stdout: sc}
	mcp.send(t, "initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "aru-e2e", "version": "0"},
	})
	mcp.notify(t, "notifications/initialized")
	text := mcp.callTool(t, "device_status", map[string]any{})
	var statusOut struct {
		Devices []any `json:"devices"`
	}
	if err := json.Unmarshal([]byte(text), &statusOut); err != nil || statusOut.Devices == nil {
		t.Fatalf("device_status via mcp did not return gateway status: %v\n%s", err, text)
	}
}
