package node

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteReadNodeConfigRoundTrip(t *testing.T) {
	dir := t.TempDir()
	cfg := NodeConfigFile{Gateway: "https://10.0.0.2:8443", GatewayPin: "sha256:" + strings.Repeat("ab", 32), Device: "box1", Resources: []string{"echo"}}
	if err := WriteNodeConfig(dir, cfg, "tok-abc"); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, NodeConfigFilename)
	tokenPath := filepath.Join(dir, NodeTokenFilename)

	// 跨发布边界：断言落盘字节（文件名、权限、JSON 字段、令牌独立成文件）。
	fi, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("node.json perm = %v, want 0600", fi.Mode().Perm())
	}
	di, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if di.Mode().Perm() != 0o700 {
		t.Fatalf("data dir perm = %v, want 0700", di.Mode().Perm())
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"gateway"`, `"gateway_pin"`, `"device"`, `"token_file"`, `"resources"`} {
		if !strings.Contains(string(raw), key) {
			t.Fatalf("node.json missing %s:\n%s", key, raw)
		}
	}
	if strings.Contains(string(raw), "tok-abc") {
		t.Fatal("node.json must not contain the token")
	}
	ti, err := os.Stat(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	if ti.Mode().Perm() != 0o600 {
		t.Fatalf("node.token perm = %v, want 0600", ti.Mode().Perm())
	}

	got, err := ReadNodeConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if got.Gateway != cfg.Gateway || got.GatewayPin != cfg.GatewayPin || got.Device != cfg.Device {
		t.Fatalf("roundtrip = %+v, want %+v", got, cfg)
	}
	abs, err := filepath.Abs(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	if got.TokenFile != abs {
		t.Fatalf("token_file = %q, want %q", got.TokenFile, abs)
	}
	tok, err := ReadNodeToken(got)
	if err != nil || tok != "tok-abc" {
		t.Fatalf("ReadNodeToken = %q, %v", tok, err)
	}
}

func TestWriteNodeConfigRejectsIncomplete(t *testing.T) {
	dir := t.TempDir()
	if err := WriteNodeConfig(dir, NodeConfigFile{Gateway: "", GatewayPin: "p", Device: "d"}, "t"); err == nil {
		t.Fatal("empty gateway accepted")
	}
	if err := WriteNodeConfig(dir, NodeConfigFile{Gateway: "g", GatewayPin: "p", Device: ""}, "t"); err == nil {
		t.Fatal("empty device accepted")
	}
	if err := WriteNodeConfig(dir, NodeConfigFile{Gateway: "g", GatewayPin: "p", Device: "d"}, ""); err == nil {
		t.Fatal("empty token accepted")
	}
	if _, err := os.Stat(filepath.Join(dir, NodeConfigFilename)); !os.IsNotExist(err) {
		t.Fatalf("partial write left node.json: %v", err)
	}
}

func TestReadNodeConfigRejectsBadFiles(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(p, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadNodeConfig(p); err == nil || !strings.Contains(err.Error(), "not valid json") {
		t.Fatalf("bad json: err=%v", err)
	}
	if err := os.WriteFile(p, []byte(`{"gateway":"g","device":"d","token_file":"t"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadNodeConfig(p); err == nil || !strings.Contains(err.Error(), "gateway_pin") {
		t.Fatalf("missing gateway_pin: err=%v", err)
	}
}

// TestMergeNodeConfig 锁「--config 与显式标志冲突时报错，不静默覆盖」：
// 同给不同值报错并点名标志；同给同值放行；只给 config 用配置值；
// env 不参与（Set 里没有它）。
func TestMergeNodeConfig(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, NodeConfigFilename)
	cfg := NodeConfigFile{
		Gateway: "https://gw:8443", GatewayPin: "sha256:" + strings.Repeat("cd", 32), Device: "box9",
	}
	if err := WriteNodeConfig(dir, cfg, "file-tok"); err != nil {
		t.Fatal(err)
	}
	loaded, err := ReadNodeConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}

	gw, pin, dev, tok, bin, err := MergeNodeConfig(loaded, NodeRunFlags{Set: map[string]bool{}})
	if err != nil || gw != cfg.Gateway || pin != cfg.GatewayPin || dev != cfg.Device || tok != "file-tok" || bin != "" {
		t.Fatalf("config only: %s %s %s %s bin=%q err=%v", gw, pin, dev, tok, bin, err)
	}

	gw, pin, dev, tok, bin, err = MergeNodeConfig(loaded, NodeRunFlags{
		Gateway: cfg.Gateway, GatewayPin: cfg.GatewayPin, Device: cfg.Device, Token: "file-tok",
		Set: map[string]bool{"gateway": true, "gateway-pin": true, "device": true, "token": true},
	})
	if err != nil || gw != cfg.Gateway || tok != "file-tok" {
		t.Fatalf("equal flags: %s %s %s %s err=%v", gw, pin, dev, tok, err)
	}

	cases := []struct {
		name  string
		flags NodeRunFlags
		flag  string
	}{
		{"gateway differs", NodeRunFlags{Gateway: "https://other:1", Set: map[string]bool{"gateway": true}}, "gateway"},
		{"pin differs", NodeRunFlags{GatewayPin: "sha256:ff", Set: map[string]bool{"gateway-pin": true}}, "gateway-pin"},
		{"device differs", NodeRunFlags{Device: "elsewhere", Set: map[string]bool{"device": true}}, "device"},
		{"token differs", NodeRunFlags{Token: "other-tok", Set: map[string]bool{"token": true}}, "token"},
	}
	for _, tc := range cases {
		_, _, _, _, _, err := MergeNodeConfig(loaded, tc.flags)
		if err == nil || !strings.Contains(err.Error(), "conflicts with") || !strings.Contains(err.Error(), "--"+tc.flag) {
			t.Fatalf("%s: err=%v, want conflict naming --%s", tc.name, err, tc.flag)
		}
	}
}

// desktop_bin 往返：join 写入 desktop_bin 时 Read 保真；无 desktop 的配置
// 不含该字段（与 M1 字节兼容）。改坏字段名或 omitempty，本测试变红。
func TestNodeConfigDesktopBinRoundTrip(t *testing.T) {
	dir := t.TempDir()
	withBin := NodeConfigFile{
		Gateway: "https://gw:8443", GatewayPin: "sha256:" + strings.Repeat("ab", 32),
		Device: "box", DesktopBin: "/opt/aru/agent-desktop",
	}
	if err := WriteNodeConfig(dir, withBin, "tok"); err != nil {
		t.Fatal(err)
	}
	loaded, err := ReadNodeConfig(filepath.Join(dir, NodeConfigFilename))
	if err != nil {
		t.Fatal(err)
	}
	if loaded.DesktopBin != "/opt/aru/agent-desktop" {
		t.Fatalf("desktop_bin = %q", loaded.DesktopBin)
	}

	dir2 := t.TempDir()
	withoutBin := NodeConfigFile{
		Gateway: "https://gw:8443", GatewayPin: "sha256:" + strings.Repeat("ab", 32), Device: "box",
	}
	if err := WriteNodeConfig(dir2, withoutBin, "tok"); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir2, NodeConfigFilename))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "desktop_bin") {
		t.Fatalf("desktop_bin leaked into echo-only config: %s", raw)
	}

	// MergeNodeConfig：配置与标志都给 desktop_bin 且同值放行、不同值报错；
	// 只给标志（旧配置无 desktop_bin）用标志值。
	loaded2, err := ReadNodeConfig(filepath.Join(dir, NodeConfigFilename))
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, _, bin, err := MergeNodeConfig(loaded2, NodeRunFlags{
		DesktopBin: "/opt/aru/agent-desktop", Set: map[string]bool{"desktop-bin": true},
	})
	if err != nil || bin != "/opt/aru/agent-desktop" {
		t.Fatalf("equal desktop-bin: bin=%q err=%v", bin, err)
	}
	_, _, _, _, _, err = MergeNodeConfig(loaded2, NodeRunFlags{
		DesktopBin: "/other/agent-desktop", Set: map[string]bool{"desktop-bin": true},
	})
	if err == nil || !strings.Contains(err.Error(), "--desktop-bin") {
		t.Fatalf("err = %v, want --desktop-bin conflict", err)
	}
	_, _, _, _, bin, err = MergeNodeConfig(loaded2, NodeRunFlags{Set: map[string]bool{}})
	if err != nil || bin != "/opt/aru/agent-desktop" {
		t.Fatalf("config-only desktop-bin: bin=%q err=%v", bin, err)
	}
}

// TestNodeTokenPlaintextBytesUnchanged 非 Windows 平台（identityProtector）：
// 默认写出的令牌文件字节与 M1/M2 完全一致——原明文，无前缀无包装。若
// DPAPI 接线错误地波及非 Windows 平台，本测试变红。
func TestNodeTokenPlaintextBytesUnchanged(t *testing.T) {
	dir := t.TempDir()
	cfg := NodeConfigFile{Gateway: "https://gw:8443", GatewayPin: "sha256:" + strings.Repeat("ab", 32), Device: "box-b"}
	if err := WriteNodeConfig(dir, cfg, "tok-plain-bytes"); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, NodeTokenFilename))
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "tok-plain-bytes" {
		t.Fatalf("node.token bytes = %q, want the exact plaintext (M1/M2 compat)", raw)
	}
	// 非 Windows 上遇到 dpapi1: 密文（从 Windows 拷来的配置）直接报错，
	// 不猜、不回退。
	cipherPath := filepath.Join(dir, "cipher.token")
	if err := os.WriteFile(cipherPath, []byte(dpapiTokenPrefix+"QUJD"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadNodeToken(&NodeConfigFile{TokenFile: cipherPath}); err == nil || !strings.Contains(err.Error(), "only be read by the Windows user") {
		t.Fatalf("dpapi payload on non-windows: err = %v, want explicit error", err)
	}
}

func TestResolveNodeDataDir(t *testing.T) {
	configDir := t.TempDir()
	configPath := filepath.Join(configDir, NodeConfigFilename)
	absConfigDir, err := filepath.Abs(configDir)
	if err != nil {
		t.Fatal(err)
	}
	differentDir := t.TempDir()
	absDifferentDir, err := filepath.Abs(differentDir)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name        string
		configPath  string
		flagDataDir string
		flagSet     bool
		want        string
		wantErr     []string
	}{
		{name: "config derives directory", configPath: configPath, want: absConfigDir},
		{name: "matching explicit directory", configPath: configPath, flagDataDir: configDir, flagSet: true, want: absConfigDir},
		{
			name: "mismatching explicit directory", configPath: configPath, flagDataDir: differentDir, flagSet: true,
			wantErr: []string{"node-data-dir-mismatch", absConfigDir, absDifferentDir},
		},
		{name: "no config preserves explicit directory", flagDataDir: "relative-node-data", flagSet: true, want: "relative-node-data"},
		{name: "no config and no explicit directory", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveNodeDataDir(tc.configPath, tc.flagDataDir, tc.flagSet)
			if len(tc.wantErr) > 0 {
				if err == nil {
					t.Fatalf("ResolveNodeDataDir() = %q, want error containing %q", got, tc.wantErr)
				}
				for _, part := range tc.wantErr {
					if !strings.Contains(err.Error(), part) {
						t.Fatalf("error %q missing %q", err, part)
					}
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("ResolveNodeDataDir() = %q, %v; want %q, nil", got, err, tc.want)
			}
		})
	}
}

func TestDefaultNodeDataDir(t *testing.T) {
	dir, err := DefaultNodeDataDir()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(filepath.ToSlash(dir), "aru/node") {
		t.Fatalf("DefaultNodeDataDir = %q, want suffix aru/node", dir)
	}
}
