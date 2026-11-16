//go:build !windows

package node

import (
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// dpapiSimProtector 仿真 Windows 保护器的落盘形状：dpapi1: + base64 密文。
// 它与真实 dpapiProtector 走同一格式层，Linux CI 据此测格式与兼容逻辑；
// 真实 DPAPI 往返只能在 Windows 真机验证（M2 手工清单）。
type dpapiSimProtector struct{}

func (dpapiSimProtector) Encrypt(token string) (string, error) {
	return dpapiTokenPrefix + base64.StdEncoding.EncodeToString([]byte(token)), nil
}

func (dpapiSimProtector) Decrypt(payload string) (string, error) {
	b, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// fakeProtector 允许单边注入失败，测解密失败路径。
type fakeProtector struct {
	encrypt func(string) (string, error)
	decrypt func(string) (string, error)
}

func (f fakeProtector) Encrypt(tok string) (string, error) { return f.encrypt(tok) }
func (f fakeProtector) Decrypt(p string) (string, error)   { return f.decrypt(p) }

func withTokenProtector(t *testing.T, p nodeTokenProtector) {
	t.Helper()
	saved := tokenProtector
	tokenProtector = p
	t.Cleanup(func() { tokenProtector = saved })
}

// TestWriteNodeConfigDpapiFormat 行为验收 1：注入 Windows 形状的保护器后，
// 写出的令牌文件以 dpapi1: 开头、不含明文、权限仍 0600；ReadNodeToken 解回
// 原令牌。改坏 decodeNodeTokenBlob 的前缀识别或 WriteNodeConfig 的加密接线，
// 本测试变红。
func TestWriteNodeConfigDpapiFormat(t *testing.T) {
	withTokenProtector(t, dpapiSimProtector{})
	dir := t.TempDir()
	cfg := NodeConfigFile{Gateway: "https://gw:8443", GatewayPin: "sha256:" + strings.Repeat("ab", 32), Device: "box-dp"}
	token := "tok-dpapi-secret"
	if err := WriteNodeConfig(dir, cfg, token); err != nil {
		t.Fatal(err)
	}
	tokenPath := filepath.Join(dir, NodeTokenFilename)
	raw, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(raw), dpapiTokenPrefix) {
		t.Fatalf("node.token = %q, want %q prefix", raw, dpapiTokenPrefix)
	}
	if strings.Contains(string(raw), token) {
		t.Fatal("node.token contains the plaintext token")
	}
	if fi, err := os.Stat(tokenPath); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("node.token perm = %v err=%v", fi.Mode().Perm(), err)
	}
	loaded, err := ReadNodeConfig(filepath.Join(dir, NodeConfigFilename))
	if err != nil {
		t.Fatal(err)
	}
	got, err := ReadNodeToken(loaded)
	if err != nil || got != token {
		t.Fatalf("ReadNodeToken = %q, %v; want the original token", got, err)
	}
}

// TestReadNodeTokenLegacyPlaintext M1/M2 兼容：无 dpapi1: 前缀的旧明文令牌
// 在任何保护器下都照常读取。改坏兼容分支（要求前缀才放行）本测试变红。
func TestReadNodeTokenLegacyPlaintext(t *testing.T) {
	withTokenProtector(t, dpapiSimProtector{})
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, NodeTokenFilename)
	if err := os.WriteFile(tokenPath, []byte("tok-legacy\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := ReadNodeToken(&NodeConfigFile{TokenFile: tokenPath})
	if err != nil || got != "tok-legacy" {
		t.Fatalf("ReadNodeToken = %q, %v; want legacy plaintext", got, err)
	}
}

// TestReadNodeTokenDecryptFailureFailsFast 行为验收 1（失败面）：带前缀但
// 解密失败时直接报错、不回退明文，且错误不含令牌明文与密文载荷。
func TestReadNodeTokenDecryptFailureFailsFast(t *testing.T) {
	token := "tok-unreadable-secret"
	payload := base64.StdEncoding.EncodeToString([]byte("ciphertext-of-another-user"))
	withTokenProtector(t, fakeProtector{
		encrypt: func(string) (string, error) { return dpapiTokenPrefix + payload, nil },
		decrypt: func(string) (string, error) { return "", errDecryptFailed },
	})
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, NodeTokenFilename)
	if err := os.WriteFile(tokenPath, []byte(dpapiTokenPrefix+payload), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := ReadNodeToken(&NodeConfigFile{TokenFile: tokenPath})
	if err == nil || !strings.Contains(err.Error(), errDecryptFailed.Error()) {
		t.Fatalf("err = %v, want decrypt failure", err)
	}
	if strings.Contains(err.Error(), token) || strings.Contains(err.Error(), payload) {
		t.Fatalf("error leaks token material: %v", err)
	}
}

var errDecryptFailed = errors.New("dpapi unprotect failed")
