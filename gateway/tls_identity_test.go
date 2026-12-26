package gateway

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/internal/tlspin"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// TestEnsureTLSIdentityPinStable 复用同一身份：两次 Ensure 与 TLSPin 的 pin
// 一致；改坏身份落盘（每次重新生成）或 TLSPin 读错文件时红。
// 文件权限（私钥 0600、证书 0644、目录 0700）一并锁死。
func TestEnsureTLSIdentityPinStable(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if _, err := TLSPin(dir); !proto.Is(err, proto.NOT_FOUND) {
		t.Fatalf("TLSPin without identity: err=%v, want NOT_FOUND", err)
	}
	c1, err := EnsureTLSIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	pin1, err := tlspin.PinOf(c1)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(pin1, tlspin.PinPrefix) || len(pin1) != len(tlspin.PinPrefix)+64 {
		t.Fatalf("pin format: %s", pin1)
	}
	c2, err := EnsureTLSIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	pin2, err := tlspin.PinOf(c2)
	if err != nil {
		t.Fatal(err)
	}
	if pin1 != pin2 {
		t.Fatalf("identity regenerated: %s != %s", pin1, pin2)
	}
	got, err := TLSPin(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got != pin1 {
		t.Fatalf("TLSPin = %s, want %s", got, pin1)
	}
	ki, err := os.Stat(filepath.Join(dir, tlsDirName, "gateway-key.pem"))
	if err != nil {
		t.Fatal(err)
	}
	if ki.Mode().Perm() != 0o600 {
		t.Fatalf("key perms = %o, want 600", ki.Mode().Perm())
	}
	ci, err := os.Stat(filepath.Join(dir, tlsDirName, "gateway-cert.pem"))
	if err != nil {
		t.Fatal(err)
	}
	if ci.Mode().Perm() != 0o644 {
		t.Fatalf("cert perms = %o, want 644", ci.Mode().Perm())
	}
	di, err := os.Stat(filepath.Join(dir, tlsDirName))
	if err != nil {
		t.Fatal(err)
	}
	if !di.IsDir() || di.Mode().Perm() != 0o700 {
		t.Fatalf("tls dir perms = %o, want 700", di.Mode().Perm())
	}
}

// TestEnsureTLSIdentityHalfDamagedFails 证书在而私钥读不了时 fail fast，
// 不静默重建身份（重建会让 pin 变化，全体客户端 pin 校验失败）。
func TestEnsureTLSIdentityHalfDamagedFails(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if _, err := EnsureTLSIdentity(dir); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(dir, tlsDirName, "gateway-key.pem")
	if err := os.Remove(keyPath); err != nil {
		t.Fatal(err)
	}
	if _, err := EnsureTLSIdentity(dir); err == nil {
		t.Fatal("half-damaged identity must fail, not silently regenerate")
	}
}
