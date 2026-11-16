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

	gw, pin, dev, tok, err := MergeNodeConfig(loaded, NodeRunFlags{Set: map[string]bool{}})
	if err != nil || gw != cfg.Gateway || pin != cfg.GatewayPin || dev != cfg.Device || tok != "file-tok" {
		t.Fatalf("config only: %s %s %s %s err=%v", gw, pin, dev, tok, err)
	}

	gw, pin, dev, tok, err = MergeNodeConfig(loaded, NodeRunFlags{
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
		_, _, _, _, err := MergeNodeConfig(loaded, tc.flags)
		if err == nil || !strings.Contains(err.Error(), "conflicts with") || !strings.Contains(err.Error(), "--"+tc.flag) {
			t.Fatalf("%s: err=%v, want conflict naming --%s", tc.name, err, tc.flag)
		}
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
