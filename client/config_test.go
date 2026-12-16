package client

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConnectionMissingDiagnostics(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	for _, tc := range []struct {
		name         string
		client       Client
		want, absent []string
	}{
		{"both", Client{}, []string{"--gateway", "ARU_GATEWAY", "--token", "ARU_TOKEN"}, nil},
		{"token", Client{Gateway: "https://example.invalid"}, []string{"--token", "ARU_TOKEN"}, []string{"--gateway", "ARU_GATEWAY"}},
		{"gateway with pin", Client{Token: "secret-value", Pin: "sha256:" + strings.Repeat("ab", 32)}, []string{"--gateway", "ARU_GATEWAY"}, []string{"--token", "ARU_TOKEN", "secret-value"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, stream := range []bool{false, true} {
				var err error
				if stream {
					_, err = tc.client.StreamWithContext(context.Background(), http.MethodGet, "/", nil, 0)
				} else {
					err = tc.client.Do(http.MethodGet, "/", nil, nil)
				}
				if err == nil {
					t.Fatal("missing connection succeeded")
				}
				for _, want := range append(tc.want, "client-config-missing", filepath.Join(xdg, "aru", "config.json")) {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error %q missing %q", err, want)
					}
				}
				for _, absent := range tc.absent {
					if strings.Contains(err.Error(), absent) {
						t.Errorf("error %q contains %q", err, absent)
					}
				}
			}
		})
	}
}

// writeConfigDir 建一个 XDG_CONFIG_HOME 形状的临时目录并写入
// config.json（默认 0600）与 token_file，返回目录路径。
func writeConfigDir(t *testing.T, cfgJSON *string, cfgMode os.FileMode, token *string, tokenMode os.FileMode) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "aru")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if cfgJSON != nil {
		if cfgMode == 0 {
			cfgMode = 0o600
		}
		if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(*cfgJSON), cfgMode); err != nil {
			t.Fatal(err)
		}
	}
	if token != nil {
		if tokenMode == 0 {
			tokenMode = 0o600
		}
		if err := os.WriteFile(filepath.Join(dir, "agent.token"), []byte(*token), tokenMode); err != nil {
			t.Fatal(err)
		}
	}
	return filepath.Dir(dir)
}

// TestResolveConnPriority 表驱动：命令行标志 > 环境变量 > config.json，
// 三个字段各验一遍。每行写全三层互异的值，断言最终值出自期望层；
// 第 1 行故意把 config.json 写成 0644 坏权限来证明「flag 全给时不读盘」
// ——若实现错误地读了配置，这一行会因 config-file-mode-too-open 变红。
func TestResolveConnPriority(t *testing.T) {
	cfgToken := "tok-from-config"
	flagGw, flagTok := "https://flag-gw:1", "tok-from-flag"
	envGw, envTok, envPin := "https://env-gw:2", "tok-from-env", "sha256:"+strings.Repeat("ee", 32)
	cfgPin := "sha256:" + strings.Repeat("cc", 32)
	cfgGw := "https://cfg-gw:3"
	tokenFile := "TOKENFILE"
	cfgJSON := `{"gateway":"` + cfgGw + `","gateway_pin":"` + cfgPin + `","token_file":"` + tokenFile + `"}`

	tests := []struct {
		name                     string
		flagGw, flagTok, flagPin string
		envGw, envTok, envPin    string
		cfgMode                  os.FileMode // 0 = 0600；非 0 用来证明该行不读配置
		wantGw, wantTok, wantPin string
	}{
		{
			name:   "flag beats env and config",
			flagGw: flagGw, flagTok: flagTok, flagPin: cfgPin,
			envGw: envGw, envTok: envTok, envPin: envPin,
			cfgMode: 0o644, // 全给时不读盘：坏权限不该报错
			wantGw:  flagGw, wantTok: flagTok, wantPin: cfgPin,
		},
		{
			name:  "env beats config",
			envGw: envGw, envTok: envTok, envPin: envPin,
			wantGw: envGw, wantTok: envTok, wantPin: envPin,
		},
		{
			name:   "config fills what flag and env leave empty",
			wantGw: cfgGw, wantTok: cfgToken, wantPin: cfgPin,
		},
		{
			// gateway/token 经 flag/env 显式给全时 config 整体不参与
			// （含 pin）：显式连接目标优先，也避免读开发机真实配置。
			name:   "explicit gateway and token bypass config entirely",
			flagGw: flagGw, envTok: envTok,
			wantGw: flagGw, wantTok: envTok, wantPin: "",
		},
		{
			name: "nothing configured anywhere yields empty values, no error",
			// config.json 不写入（cfgJSON nil 分支由 helper 控制，见下方定制）
			wantGw: "", wantTok: "", wantPin: "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var cfg *string
			if tc.name != "nothing configured anywhere yields empty values, no error" {
				c := strings.ReplaceAll(cfgJSON, "TOKENFILE", "agent.token")
				cfg = &c
			}
			xdg := writeConfigDir(t, cfg, tc.cfgMode, &cfgToken, 0o600)
			t.Setenv("XDG_CONFIG_HOME", xdg)
			t.Setenv("ARU_GATEWAY", tc.envGw)
			t.Setenv("ARU_TOKEN", tc.envTok)
			t.Setenv("ARU_GATEWAY_PIN", tc.envPin)

			gw, tok, pin, err := resolveConn(tc.flagGw, tc.flagTok, tc.flagPin)
			if err != nil {
				t.Fatalf("resolveConn error: %v", err)
			}
			if gw != tc.wantGw || tok != tc.wantTok || pin != tc.wantPin {
				t.Fatalf("resolveConn = (%q, %q, %q), want (%q, %q, %q)",
					gw, tok, pin, tc.wantGw, tc.wantTok, tc.wantPin)
			}
		})
	}
}

// TestResolveConnConfigErrors 表驱动：坏配置一律 fail fast，错误码
// config-file-mode-too-open 锁定权限过宽路径；config.json 里的 token
// 字段按未知字段拒绝（令牌本体只允许住在 token_file）。
func TestResolveConnConfigErrors(t *testing.T) {
	cfgToken := "tok-from-config"
	goodJSON := `{"gateway":"https://cfg-gw:8443","gateway_pin":"sha256:` + strings.Repeat("ab", 32) + `","token_file":"agent.token"}`

	tests := []struct {
		name      string
		cfgJSON   string
		cfgMode   os.FileMode
		token     *string
		tokenMode os.FileMode
		wantErr   string
	}{
		{
			name:    "config mode too open",
			cfgJSON: goodJSON,
			cfgMode: 0o644,
			token:   &cfgToken,
			wantErr: configModeTooOpen,
		},
		{
			name:      "token file mode too open",
			cfgJSON:   goodJSON,
			token:     &cfgToken,
			tokenMode: 0o644,
			wantErr:   configModeTooOpen,
		},
		{
			name:    "token body field in config rejected as unknown",
			cfgJSON: `{"gateway":"https://g:1","gateway_pin":"sha256:` + strings.Repeat("ab", 32) + `","token_file":"agent.token","token":"tok-body"}`,
			token:   &cfgToken,
			wantErr: "unknown field",
		},
		{
			name:    "unknown field rejected",
			cfgJSON: `{"gateway":"https://g:1","gateway_pin":"sha256:` + strings.Repeat("ab", 32) + `","token_file":"agent.token","extra":1}`,
			token:   &cfgToken,
			wantErr: "unknown field",
		},
		{
			name:    "malformed json rejected",
			cfgJSON: `{"gateway": `,
			wantErr: "invalid",
		},
		{
			name:    "trailing content rejected",
			cfgJSON: goodJSON + ` {}`,
			token:   &cfgToken,
			wantErr: "trailing content",
		},
		{
			name:    "missing token file is a config error, not unconfigured",
			cfgJSON: goodJSON,
			wantErr: "cannot read token_file",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			xdg := writeConfigDir(t, &tc.cfgJSON, tc.cfgMode, tc.token, tc.tokenMode)
			t.Setenv("XDG_CONFIG_HOME", xdg)

			gw, tok, pin, err := resolveConn("", "", "")
			if err == nil {
				t.Fatalf("resolveConn succeeded with (%q, %q, %q), want error %q", gw, tok, pin, tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %q does not mention %q", err.Error(), tc.wantErr)
			}
		})
	}
}

// TestResolveConnTokenFileTrimmed：token_file 尾部换行（编辑器常态）不进令牌。
func TestResolveConnTokenFileTrimmed(t *testing.T) {
	token := "tok-with-newline\n"
	cfgJSON := `{"gateway":"https://cfg-gw:8443","gateway_pin":"sha256:` + strings.Repeat("ab", 32) + `","token_file":"agent.token"}`
	xdg := writeConfigDir(t, &cfgJSON, 0, &token, 0o600)
	t.Setenv("XDG_CONFIG_HOME", xdg)

	_, tok, _, err := resolveConn("", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if tok != "tok-with-newline" {
		t.Fatalf("token = %q, want trimmed value", tok)
	}
}

// TestResolveConnPartialConfig：config 只写部分字段时字段级合并，
// 缺的字段保持空值，连接使用时才报缺项。
func TestResolveConnPartialConfig(t *testing.T) {
	cfgJSON := `{"gateway":"https://cfg-gw-only:8443"}`
	xdg := writeConfigDir(t, &cfgJSON, 0, nil, 0)
	t.Setenv("XDG_CONFIG_HOME", xdg)

	t.Setenv("ARU_GATEWAY", "")
	t.Setenv("ARU_TOKEN", "")
	gw, tok, pin, err := resolveConn("", "", "")
	if err != nil || gw != "https://cfg-gw-only:8443" || tok != "" || pin != "" {
		t.Fatalf("resolveConn = (%q, %q, %q), %v", gw, tok, pin, err)
	}
}

// TestConfigFilePathWindowsShape 记录 Windows 缺省路径决策：%APPDATA%\aru\config.json。
// 路径选择逻辑按 GOOS 分支，本测试只锁 XDG 分支与 home 分支的形状。
func TestConfigFilePathWindowsShape(t *testing.T) {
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
			env := map[string]string{}
			if tc.xdg {
				env["XDG_CONFIG_HOME"] = xdg
			}
			if tc.app {
				env["APPDATA"] = app
			}
			bases := map[string]string{"home": filepath.Join(home, ".config"), "app": app, "xdg": xdg}
			for name, base := range bases {
				dir := filepath.Join(base, "aru")
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"gateway":"`+name+`","token_file":"agent.token"}`), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "agent.token"), []byte("token-"+name), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			path, err := ConfigFilePathFor("windows", func(key string) string { return env[key] }, func() (string, error) { return home, nil })
			if err != nil || path != filepath.Join(bases[tc.selected], "aru", "config.json") {
				t.Fatalf("path %q: %v", path, err)
			}
			cfg, err := loadConfigFile(path)
			if err != nil || cfg.Gateway != tc.selected {
				t.Fatalf("config %v: %v", cfg, err)
			}
			token, err := readTokenFile(filepath.Join(filepath.Dir(path), cfg.TokenFile))
			if err != nil || token != "token-"+tc.selected {
				t.Fatalf("token %q: %v", token, err)
			}
		})
	}
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	p, err := ConfigFilePath()
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(xdg, "aru", "config.json"); p != want {
		t.Fatalf("configFilePath = %q, want %q", p, want)
	}
	t.Setenv("XDG_CONFIG_HOME", "")
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no HOME in test environment")
	}
	p, err = ConfigFilePath()
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(home, ".config", "aru", "config.json"); p != want {
		t.Fatalf("configFilePath = %q, want %q", p, want)
	}
}
