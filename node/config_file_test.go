package node

import (
	"bytes"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"slices"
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
	if strings.Contains(string(raw), `"path"`) {
		t.Fatalf("legacy node.json bytes changed: optional path was emitted:\n%s", raw)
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

	got, err := MergeNodeConfig(loaded, NodeRunFlags{Set: map[string]bool{}})
	if err != nil || got.Gateway != cfg.Gateway || got.Pin != cfg.GatewayPin || got.Device != cfg.Device || got.Token != "file-tok" || got.DesktopBin != "" || got.AllowExec || got.AllowFS || got.FSRoots != nil {
		t.Fatalf("config only: %+v err=%v", got, err)
	}

	got, err = MergeNodeConfig(loaded, NodeRunFlags{
		Gateway: cfg.Gateway, GatewayPin: cfg.GatewayPin, Device: cfg.Device, Token: "file-tok",
		Set: map[string]bool{"gateway": true, "gateway-pin": true, "device": true, "token": true},
	})
	if err != nil || got.Gateway != cfg.Gateway || got.Token != "file-tok" || got.AllowExec {
		t.Fatalf("equal flags: %+v err=%v", got, err)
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
		if _, err := MergeNodeConfig(loaded, tc.flags); err == nil || !strings.Contains(err.Error(), "conflicts with") || !strings.Contains(err.Error(), "--"+tc.flag) {
			t.Fatalf("%s: err=%v, want conflict naming --%s", tc.name, err, tc.flag)
		}
	}
}

func TestMergeNodeConfigAllowExec(t *testing.T) {
	cfg := &NodeConfigFile{Gateway: "https://gw:8443", GatewayPin: "sha256:" + strings.Repeat("ab", 32), Device: "box", AllowExec: true}
	got, err := MergeNodeConfig(cfg, NodeRunFlags{Set: map[string]bool{}})
	if err != nil || !got.AllowExec {
		t.Fatalf("config allow_exec=true: got=%+v err=%v", got, err)
	}
	got, err = MergeNodeConfig(cfg, NodeRunFlags{
		Set: map[string]bool{"allow-exec": true},
	})
	if err == nil || !strings.Contains(err.Error(), "--allow-exec") || !strings.Contains(err.Error(), "conflicts with") {
		t.Fatalf("explicit false with allow_exec=true: got=%+v err=%v, want conflict", got, err)
	}
	got, err = MergeNodeConfig(cfg, NodeRunFlags{
		AllowExec: true, Set: map[string]bool{"allow-exec": true},
	})
	if err != nil || !got.AllowExec {
		t.Fatalf("equal explicit allow-exec: got=%+v err=%v", got, err)
	}
}

// allow-fs 与 fs-root 走同一合并契约：配置决定、显式同值放行、不同值报冲突；
// --fs-root 未开 allow-fs 时明确拒绝（不静默无效）。改坏 fs 冲突检查或
// 隐含语义会红。
func TestMergeNodeConfigAllowFS(t *testing.T) {
	roots := []string{"/srv/share", "/tmp/out"}
	cfg := &NodeConfigFile{Gateway: "https://gw:8443", GatewayPin: "sha256:" + strings.Repeat("cd", 32), Device: "box", AllowFS: true, FSRoots: roots}
	got, err := MergeNodeConfig(cfg, NodeRunFlags{Set: map[string]bool{}})
	if err != nil || !got.AllowFS || !slices.Equal(got.LegacyFSRoots, roots) {
		t.Fatalf("config allow_fs: got=%+v err=%v", got, err)
	}
	got, err = MergeNodeConfig(cfg, NodeRunFlags{AllowFS: true, FSRoots: roots, Set: map[string]bool{"allow-fs": true, "fs-root": true}})
	if err != nil || !got.AllowFS || !slices.Equal(got.FSRoots, roots) {
		t.Fatalf("equal explicit fs flags: got=%+v err=%v", got, err)
	}
	if _, err = MergeNodeConfig(cfg, NodeRunFlags{Set: map[string]bool{"allow-fs": true}}); err == nil || !strings.Contains(err.Error(), "--allow-fs") {
		t.Fatalf("allow-fs conflict: err=%v", err)
	}
	merged, err := MergeNodeConfig(cfg, NodeRunFlags{FSRoots: []string{"/other"}, Set: map[string]bool{"fs-root": true}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = New(Config{GatewayURL: cfg.Gateway, Token: "t", Device: cfg.Device, DataDir: t.TempDir(), AllowFS: true, LegacyFSRoots: merged.LegacyFSRoots, FSRoots: merged.FSRoots}); err == nil || !strings.Contains(err.Error(), "--fs-root") {
		t.Fatalf("fs-root conflict: err=%v", err)
	}
	if _, err = MergeNodeConfig(&NodeConfigFile{Gateway: "https://gw:8443", GatewayPin: "p", Device: "b"}, NodeRunFlags{FSRoots: roots, Set: map[string]bool{"fs-root": true}}); err == nil || !strings.Contains(err.Error(), "--fs-root requires --allow-fs") {
		t.Fatalf("fs-root without allow-fs: err=%v", err)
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
	got, err := MergeNodeConfig(loaded2, NodeRunFlags{
		DesktopBin: "/opt/aru/agent-desktop", Set: map[string]bool{"desktop-bin": true},
	})
	if err != nil || got.DesktopBin != "/opt/aru/agent-desktop" {
		t.Fatalf("equal desktop-bin: got=%+v err=%v", got, err)
	}
	_, err = MergeNodeConfig(loaded2, NodeRunFlags{
		DesktopBin: "/other/agent-desktop", Set: map[string]bool{"desktop-bin": true},
	})
	if err == nil || !strings.Contains(err.Error(), "--desktop-bin") {
		t.Fatalf("err = %v, want --desktop-bin conflict", err)
	}
	got, err = MergeNodeConfig(loaded2, NodeRunFlags{Set: map[string]bool{}})
	if err != nil || got.DesktopBin != "/opt/aru/agent-desktop" {
		t.Fatalf("config-only desktop-bin: got=%+v err=%v", got, err)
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

func TestValidateNodeEnvPath(t *testing.T) {
	abs := t.TempDir()
	validTwo := abs + string(filepath.ListSeparator) + filepath.Dir(abs)
	cases := []struct {
		name    string
		path    string
		wantErr bool
	}{
		{"one absolute entry", abs, false},
		{"multiple absolute entries", validTwo, false},
		{"empty path", "", true},
		{"relative entry", "relative", true},
		{"empty entry", abs + string(filepath.ListSeparator) + filepath.Dir(abs) + string(filepath.ListSeparator), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateNodeEnvPath(tc.path)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ValidateNodeEnvPath(%q) error = %v, wantErr=%t", tc.path, err, tc.wantErr)
			}
			if err != nil && !strings.HasPrefix(err.Error(), "node-env-path-invalid") {
				t.Fatalf("error = %v, want node-env-path-invalid prefix", err)
			}
		})
	}
}

func TestResolveNodeEnvPathPriorityAndValidation(t *testing.T) {
	caller := t.TempDir()
	existing := filepath.Dir(caller)
	explicit := filepath.Join(existing, "explicit")
	cases := []struct {
		name        string
		platform    string
		explicit    string
		explicitSet bool
		existing    string
		caller      string
		wantPath    string
		wantSource  string
		wantErr     bool
	}{
		{"flag wins", "linux", explicit, true, existing, caller, explicit, "flag", false},
		{"Windows explicit still wins", "windows", explicit, true, existing, caller, explicit, "flag", false},
		{"existing wins", "linux", "", false, existing, caller, existing, "existing", false},
		{"caller default", "darwin", "", false, "", caller, caller, "caller", false},
		{"Windows omits caller", "windows", "", false, "", caller + string(filepath.ListSeparator), "", "", false},
		{"explicit empty is invalid", "windows", "", true, existing, caller, "", "", true},
		{"empty caller is invalid", "linux", "", false, "", "", "", "", true},
		{"Darwin empty caller is invalid", "darwin", "", false, "", "", "", "", true},
		{"relative selected path is invalid", "linux", "relative", true, existing, caller, "", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, source, err := resolveNodeEnvPath(tc.platform, tc.explicit, tc.explicitSet, tc.existing, tc.caller)
			if tc.wantErr {
				if err == nil || !strings.HasPrefix(err.Error(), "node-env-path-invalid") {
					t.Fatalf("resolveNodeEnvPath error = %v, want node-env-path-invalid", err)
				}
				return
			}
			if err != nil || got != tc.wantPath || source != tc.wantSource {
				t.Fatalf("resolveNodeEnvPath = (%q, %q, %v), want (%q, %q, nil)", got, source, err, tc.wantPath, tc.wantSource)
			}
		})
	}
}

func TestNodeConfigMissingAllowExecDefaultsFalse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "node.json")
	legacy := []byte(`{"gateway":"https://gw:8443","gateway_pin":"sha256:` + strings.Repeat("ab", 32) + `","device":"box","token_file":"node.token"}`)
	if err := os.WriteFile(path, legacy, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := ReadNodeConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AllowExec {
		t.Fatalf("legacy config allow_exec = %t, want false", cfg.AllowExec)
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

func TestLegacyFSRootsMigrationNotice(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, NodeConfigFilename)
	root := t.TempDir()
	rootJSON, err := json.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	data := `{"gateway":"https://example.test","gateway_pin":"pin","device":"device","token_file":"token","allow_fs":true,"fs_roots":[` + string(rootJSON) + `]}`
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)
	cfg, err := ReadNodeConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if buf.Len() != 0 {
		t.Fatalf("read must be silent: %q", buf.String())
	}
	_, err = New(Config{GatewayURL: cfg.Gateway, Token: "t", Device: cfg.Device, DataDir: dir, AllowFS: true, LegacyFSRoots: cfg.FSRoots})
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.FSRoots) != 1 || cfg.FSRoots[0] != root || !strings.Contains(buf.String(), filepath.Join(dir, "fs.json")) {
		t.Fatalf("cfg=%+v log=%q", cfg, buf.String())
	}
}
