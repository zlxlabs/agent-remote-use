package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/node"
)

// 令牌封存准入与锁拒绝文案（#303）：node.token.leaving 存在 → 拒绝上线；
// 缺失 → 放行；查询故障 fail loud；锁被占 → node-admission-denied 前缀。
// 改坏准入顺序或吞掉拒绝路径，本测试变红（failure-visibility: locked-by）。
func TestNodeRunAdmissionTokenSeal(t *testing.T) {
	dir := t.TempDir()
	cfg := &node.NodeConfigFile{TokenFile: filepath.Join(dir, node.NodeTokenFilename)}
	t.Run("seal present denies admission", func(t *testing.T) {
		if err := os.WriteFile(cfg.TokenFile+node.NodeTokenLeavingSuffix, []byte("sealed"), 0o600); err != nil {
			t.Fatal(err)
		}
		err := checkTokenSeal(cfg)
		if err == nil || !strings.Contains(err.Error(), "node-admission-denied") ||
			!strings.Contains(err.Error(), "admission token revoked") {
			t.Fatalf("err = %v, want node-admission-denied admission-token-revoked", err)
		}
	})
	t.Run("no seal admits", func(t *testing.T) {
		if err := os.Remove(cfg.TokenFile + node.NodeTokenLeavingSuffix); err != nil {
			t.Fatal(err)
		}
		if err := checkTokenSeal(cfg); err != nil {
			t.Fatalf("err = %v, want nil (token not sealed)", err)
		}
	})
	t.Run("stat failure fails loud", func(t *testing.T) {
		// TokenFile 的父路径是文件 → stat 得 ENOTDIR（root 权限也复现的
		// 查询故障形状），必须 fail loud 而不是当无封存放行。
		blocker := filepath.Join(dir, "blocked-file")
		if err := os.WriteFile(blocker, []byte("not a dir"), 0o600); err != nil {
			t.Fatal(err)
		}
		sealCfg := &node.NodeConfigFile{TokenFile: filepath.Join(blocker, node.NodeTokenFilename)}
		err := checkTokenSeal(sealCfg)
		if err == nil || strings.Contains(err.Error(), "node-admission-denied") {
			t.Fatalf("err = %v, want loud non-denial error for unreadable seal path", err)
		}
	})
	t.Run("data-dir seal present denies", func(t *testing.T) {
		if err := os.WriteFile(filepath.Join(dir, node.NodeTokenFilename)+node.NodeTokenLeavingSuffix, []byte("sealed"), 0o600); err != nil {
			t.Fatal(err)
		}
		err := checkDataDirSeal(dir)
		if err == nil || !strings.Contains(err.Error(), "node-admission-denied") {
			t.Fatalf("err = %v, want data-dir seal denial", err)
		}
	})
	t.Run("lock held wraps admission denial", func(t *testing.T) {
		err := admissionDenial(errNodeLockHeld)
		if !strings.Contains(err.Error(), "node-admission-denied") || !errors.Is(err, errNodeLockHeld) {
			t.Fatalf("err = %v, want admission-denied wrapping the held sentinel", err)
		}
		plain := errors.New("open node.lock: permission denied")
		if got := admissionDenial(plain); got != plain {
			t.Fatalf("err = %v, want passthrough for non-held failures", got)
		}
	})
}
