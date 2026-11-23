package main

// R4 审查（commit 68d42ba）在 cmd 层的两个阻断复现：
//   R4-1 leave 的字节 1 与字节 0 取的是 locate 返回的原拼写目录，而任务归属
//        用 resolver——leave 可以在真实节点仍持字节 0 时报告成功并只删掉别名。
//   R4-1 node run 的准入锁用解析后的目录，读配置仍用原始 --config 入参。
//
// 两个用例都用真实的跨目录文件别名（宿主符号链接）与注入的 resolver（对应
// Windows 句柄最终路径）复现，不要求 Windows API。改坏「解析结果被丢弃」时
// 锁目录与磁盘结果都会变红。

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/node"
)

// r4DirLock 记录每次取锁用的目录（lifecycleMutex 只判互斥、不看目录）。
type r4DirLock struct {
	mu      sync.Mutex
	dirs    []string
	holding bool
}

func (l *r4DirLock) acquire(dir string) (func() error, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.dirs = append(l.dirs, dir)
	if l.holding {
		return nil, errLifecycleBusy
	}
	l.holding = true
	return func() error {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.holding = false
		return nil
	}, nil
}

func (l *r4DirLock) recorded() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string{}, l.dirs...)
}

func withResolvedConfigAlias(t *testing.T, aliasConfig, realConfig string) {
	t.Helper()
	previous := resolveWindowsInstallConfig
	resolveWindowsInstallConfig = func(p string) (string, error) {
		if p == aliasConfig {
			return realConfig, nil
		}
		return p, nil
	}
	t.Cleanup(func() { resolveWindowsInstallConfig = previous })
}

// R4-1（leave）：--config 指向跨目录文件别名时，字节 1 与字节 0 都必须落在
// 解析后的真实目录，清理也只删真实材料。旧实现两把锁都在别名目录、只删链接，
// 真实节点的字节 0 仍被占用而 leave 已返回成功。
func TestR4LeaveAliasUsesResolvedConfigForBothLocks(t *testing.T) {
	restoreLifecycleHooks(t)
	root := t.TempDir()
	realDir := filepath.Join(root, "actual")
	aliasDir := filepath.Join(root, "alias")
	for _, dir := range []string{realDir, aliasDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	realConfig, realToken := prepareLeaveConfig(t, realDir, "secret-node-token")
	aliasConfig := filepath.Join(aliasDir, node.NodeConfigFilename)
	if err := os.Symlink(realConfig, aliasConfig); err != nil {
		t.Fatal(err)
	}
	withResolvedConfigAlias(t, aliasConfig, realConfig)

	lifecycle := &r4DirLock{}
	acquireLifecycleLock = lifecycle.acquire
	var nodeLockDirs []string
	previousWait := acquireNodeLockWait
	acquireNodeLockWait = func(dataDir string, _ time.Time) (func() error, error) {
		nodeLockDirs = append(nodeLockDirs, dataDir)
		return func() error { return nil }, nil
	}
	t.Cleanup(func() { acquireNodeLockWait = previousWait })

	deps := leaveDeps{
		goos: "windows", home: func() (string, error) { return root, nil },
		runner: &leaveTestTaskRunner{}, remove: func(string, string, string) error { return nil },
		stopDeadline: time.Millisecond,
	}
	var stdout, stderr strings.Builder
	code := runLeaveWithDeps([]string{"--config", aliasConfig}, deps, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	if got := lifecycle.recorded(); len(got) != 1 || filepath.Clean(got[0]) != filepath.Clean(realDir) {
		t.Fatalf("lifecycle lock dirs = %v, want exactly [%s] (alias dir must not own the lock)", got, realDir)
	}
	if len(nodeLockDirs) != 1 || filepath.Clean(nodeLockDirs[0]) != filepath.Clean(realDir) {
		t.Fatalf("byte 0 lock dirs = %v, want exactly [%s]", nodeLockDirs, realDir)
	}
	// 真实材料被清理；别名链接本身不是安装材料（悬空即可，不得成为唯一被删的东西）。
	for _, path := range []string{realConfig, realToken, realToken + node.NodeTokenLeavingSuffix} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("real material %s still present: %v", path, err)
		}
	}
}

// R4-1（node run）：准入锁用解析后的目录，读配置必须同一个 --config 身份。
// 别名路径在磁盘上不存在（resolver 是唯一映射来源），真实 config 缺 token_file
// 让 runNode 在读配置这一步就 fail loud —— 旧实现会用原入参读配置并报 no such
// file，新实现读到真实 config 并报字段缺失。不进入网络循环。
func TestR4NodeRunReadsResolvedConfig(t *testing.T) {
	restoreLifecycleHooks(t)
	nodeLockAdmissionEnabled = true
	root := t.TempDir()
	realDir := filepath.Join(root, "actual")
	if err := os.MkdirAll(realDir, 0o700); err != nil {
		t.Fatal(err)
	}
	realConfig := filepath.Join(realDir, node.NodeConfigFilename)
	if err := os.WriteFile(realConfig, []byte(`{"gateway":"https://127.0.0.1:1","gateway_pin":"sha256:`+
		strings.Repeat("a", 64)+`","device":"device-a"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	aliasConfig := filepath.Join(root, "alias", node.NodeConfigFilename)
	withResolvedConfigAlias(t, aliasConfig, realConfig)

	var lockDir string
	holdNodeAdmissionLock = func(dir string) error {
		lockDir = dir
		return nil
	}
	errBuf, restoreErr := captureStderr(t)
	code := runNode([]string{"run", "--config", aliasConfig})
	restoreErr()
	if code != 1 {
		t.Fatalf("runNode exit=%d stderr=%q, want 1 on unusable config", code, errBuf.String())
	}
	if filepath.Clean(lockDir) != filepath.Clean(realDir) {
		t.Fatalf("admission lock dir = %q, want resolved %q", lockDir, realDir)
	}
	if strings.Contains(errBuf.String(), "no such file") || strings.Contains(errBuf.String(), aliasConfig) {
		t.Fatalf("node run read the unresolved --config path: %s", errBuf.String())
	}
	if !strings.Contains(errBuf.String(), "token_file") {
		t.Fatalf("stderr = %q, want the resolved config's field error", errBuf.String())
	}
}
