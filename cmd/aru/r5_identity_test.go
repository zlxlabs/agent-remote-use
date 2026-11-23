package main

// R5 审查（commit c0935c0）在 cmd 层的反例与保护：
//   R5-1 CLI Windows join 解析到非标准文件名（custom.json / Node.json）时必须在
//        取锁和 HTTP 前拒绝；leave 与手工 node run 仍接受自定义 config 文件名。
//   R5-3 非 Windows（nodeLockAdmissionEnabled=false）node run 必须按原始 --config
//        参数读盘，不能因 filepath.Abs 提前消掉 link/.. 而改读另一文件。

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/internal/tlspin"
	"github.com/zlxlabs/agent-remote-use/node"
)

func TestR5CLIJoinRejectsNonStandardConfigBeforeLockAndHTTP(t *testing.T) {
	for _, tc := range []struct {
		name       string
		targetFile string
	}{
		{name: "custom.json", targetFile: "custom.json"},
		{name: "Node.json", targetFile: "Node.json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			restoreLifecycleHooks(t)
			prevJoinResolve := resolveWindowsJoinConfig
			t.Cleanup(func() { resolveWindowsJoinConfig = prevJoinResolve })

			root := t.TempDir()
			realDir := filepath.Join(root, "real")
			aliasDir := filepath.Join(root, "alias")
			for _, dir := range []string{realDir, aliasDir} {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			targetPath := filepath.Join(realDir, tc.targetFile)
			if err := os.WriteFile(targetPath, []byte("keep-custom"), 0o600); err != nil {
				t.Fatal(err)
			}
			aliasConfig := filepath.Join(aliasDir, node.NodeConfigFilename)
			if err := os.Symlink(targetPath, aliasConfig); err != nil {
				t.Fatal(err)
			}

			resolveWindowsJoinConfig = func(p string) (string, error) {
				if filepath.Clean(p) == filepath.Clean(aliasConfig) {
					return node.ResolveWindowsNodeConfigIdentity(targetPath)
				}
				return node.ResolveWindowsNodeConfigIdentity(p)
			}

			lockCalls := 0
			acquireLifecycleLock = func(string) (func() error, error) {
				lockCalls++
				return func() error { return nil }, nil
			}
			httpHits := 0
			srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { httpHits++ }))
			t.Cleanup(srv.Close)
			sum := sha256.Sum256(srv.Certificate().RawSubjectPublicKeyInfo)
			pin := tlspin.PinPrefix + hex.EncodeToString(sum[:])

			restoreStdin := withStdin(t, mustJoinInvite(t, srv.URL, pin))
			errBuf, restoreErr := captureStderr(t)
			code := runJoin([]string{"--data-dir", aliasDir, "--device-name", "r5-cli", "--no-service"})
			restoreErr()
			restoreStdin()

			if code != 1 || !strings.Contains(errBuf.String(), "windows-install-identity-invalid") {
				t.Fatalf("code=%d stderr=%q, want exit 1 with windows-install-identity-invalid", code, errBuf.String())
			}
			if lockCalls != 0 {
				t.Fatalf("lifecycle lock acquired %d times, want 0", lockCalls)
			}
			if httpHits != 0 {
				t.Fatalf("http hits = %d, want 0", httpHits)
			}
			if _, statErr := os.Stat(filepath.Join(realDir, node.NodeConfigFilename)); !os.IsNotExist(statErr) {
				t.Fatalf("unexpected real/node.json created or stat error: %v", statErr)
			}
		})
	}
}

func TestR5LeaveAndNodeRunStillAcceptCustomConfig(t *testing.T) {
	t.Run("leave accepts symlink to custom config", func(t *testing.T) {
		restoreLifecycleHooks(t)
		root := t.TempDir()
		realDir := filepath.Join(root, "actual")
		aliasDir := filepath.Join(root, "alias")
		for _, dir := range []string{realDir, aliasDir} {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		realToken := filepath.Join(realDir, node.NodeTokenFilename)
		if err := os.WriteFile(realToken, []byte("secret-node-token\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		customConfig := filepath.Join(realDir, "custom.json")
		cfgBody := `{"gateway":"https://127.0.0.1:1","gateway_pin":"sha256:` +
			strings.Repeat("a", 64) + `","device":"device-a","token_file":"` + realToken + `"}`
		if err := os.WriteFile(customConfig, []byte(cfgBody), 0o600); err != nil {
			t.Fatal(err)
		}
		aliasConfig := filepath.Join(aliasDir, "alias-custom.json")
		if err := os.Symlink(customConfig, aliasConfig); err != nil {
			t.Fatal(err)
		}
		withResolvedConfigAlias(t, aliasConfig, customConfig)

		acquireLifecycleLock = func(string) (func() error, error) { return func() error { return nil }, nil }
		previousWait := acquireNodeLockWait
		acquireNodeLockWait = func(string, time.Time) (func() error, error) { return func() error { return nil }, nil }
		t.Cleanup(func() { acquireNodeLockWait = previousWait })

		deps := leaveDeps{
			goos: "windows", home: func() (string, error) { return root, nil },
			runner: &leaveTestTaskRunner{}, remove: func(string, string, string) error { return nil },
			stopDeadline: time.Millisecond,
		}
		var stdout, stderr strings.Builder
		code := runLeaveWithDeps([]string{"--config", aliasConfig}, deps, &stdout, &stderr)
		if code != 0 {
			t.Fatalf("leave custom config failed: code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
		}
		if _, err := os.Stat(customConfig); !os.IsNotExist(err) {
			t.Fatalf("custom config still present after leave: %v", err)
		}
	})

	t.Run("node run accepts custom config", func(t *testing.T) {
		restoreLifecycleHooks(t)
		nodeLockAdmissionEnabled = true
		holdNodeAdmissionLock = func(string) error { return nil }

		customConfig := filepath.Join(t.TempDir(), "custom.json")
		if err := os.WriteFile(customConfig, []byte(`{"gateway":"https://127.0.0.1:1","gateway_pin":"sha256:`+
			strings.Repeat("a", 64)+`","device":"device-a"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		errBuf, restoreErr := captureStderr(t)
		code := runNode([]string{"run", "--config", customConfig})
		restoreErr()
		if code != 1 {
			t.Fatalf("runNode exit=%d stderr=%q, want 1", code, errBuf.String())
		}
		if strings.Contains(errBuf.String(), "windows-install-identity-invalid") {
			t.Fatalf("node run unexpectedly rejected custom config name: %s", errBuf.String())
		}
		if !strings.Contains(errBuf.String(), "token_file") {
			t.Fatalf("stderr = %q, want token_file validation error", errBuf.String())
		}
	})
}

func TestR5LinuxNodeRunReadsOriginalConfigPathWithSymlinkTraversal(t *testing.T) {
	restoreLifecycleHooks(t)
	nodeLockAdmissionEnabled = false

	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "a", "b"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "a", "b"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	// 词法清理路径 root/node.json 放损坏 JSON 作诱饵；内核按链接解出的
	// root/a/node.json 是缺 token_file 的合法 JSON。
	if err := os.WriteFile(filepath.Join(root, node.NodeConfigFilename), []byte("not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a", node.NodeConfigFilename), []byte(`{"gateway":"https://127.0.0.1:1","gateway_pin":"sha256:`+
		strings.Repeat("a", 64)+`","device":"device-a"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// 不能用 filepath.Join(..., "link", "..", ...)：Join 自己会 Clean 掉 link/..，
	// 传不进真实命令行参数。
	configArg := filepath.Join(root, "link") + string(filepath.Separator) + ".." + string(filepath.Separator) + node.NodeConfigFilename
	errBuf, restoreErr := captureStderr(t)
	code := runNode([]string{"run", "--config", configArg})
	restoreErr()

	if code != 1 {
		t.Fatalf("runNode exit=%d stderr=%q, want 1", code, errBuf.String())
	}
	if !strings.Contains(errBuf.String(), "token_file") {
		t.Fatalf("stderr = %q, want token_file error from kernel-resolved config", errBuf.String())
	}
	if strings.Contains(errBuf.String(), "invalid character") {
		t.Fatalf("stderr = %q, node run read lexically cleaned decoy instead of original --config", errBuf.String())
	}
}
