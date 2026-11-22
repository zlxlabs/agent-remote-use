package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"

	"github.com/zlxlabs/agent-remote-use/node"
)

// node.lock 与令牌封存准入（#303）。同一文件两个独立区间：节点持字节 0
// 至进程 rundown（不显式 release）；join/leave 持字节 1 覆盖整段管理操作，
// 冲突立即 node-lifecycle-busy。锁实现（LockFileEx）在平台专属文件；本文件
// 承载跨平台可测的判定与 CLI 可注入边界。

const (
	nodeLockOffsetNode      uint32 = 0
	nodeLockOffsetLifecycle uint32 = 1
)

// errLifecycleBusy 是 join/leave 字节 1 冲突的可见标记（立即失败，不等待）。
var errLifecycleBusy = errors.New("node-lifecycle-busy: another join or leave is in progress")

// nodeLockAdmissionEnabled 控制节点字节 0 准入与 raw data-dir 封存检查。
// 生产默认仅 Windows；Linux 测试置 true 并注入 holdNodeAdmissionLock。
var nodeLockAdmissionEnabled = runtime.GOOS == "windows"

// acquireLifecycleLock 立即取得字节 1。非 Windows 默认 no-op；Windows 由
// init 换成 LockFileEx。测试替换本变量断言 CLI 调用边界。
var acquireLifecycleLock = acquireLifecycleLockNoop

// holdNodeAdmissionLock 取得字节 0 并保持到进程退出，不返回 release。
var holdNodeAdmissionLock = holdNodeAdmissionLockNoop

// recheckTaskParentAfterLock 在取得字节 0 后同步复查任务父句柄。
var recheckTaskParentAfterLock = func() error { return nil }

// startTaskRunFn 默认 startTaskRun；Linux 测试替换以免 --from-task 被桩拒绝。
var startTaskRunFn = startTaskRun

// leavePauseAfterReadToken 是 leave 读完令牌后的测试暂停点。
var leavePauseAfterReadToken = func() {}

// heldNodeLockRelease 保存节点字节 0 的 release 闭包，仅防 GC，生产永不调用。
var heldNodeLockRelease func() error

func acquireLifecycleLockNoop(string) (func() error, error) {
	return func() error { return nil }, nil
}

func holdNodeAdmissionLockNoop(string) error { return nil }

func applyLifecycleRelease(release func() error, stderr io.Writer, code int) int {
	if release == nil {
		return code
	}
	if err := release(); err != nil {
		fmt.Fprintln(stderr, err.Error())
		if code == 0 {
			return 1
		}
	}
	return code
}

func checkLeavingPresent(path string) error {
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("node-admission-denied: admission token revoked (%s present)", filepath.Base(path))
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("stat %s: %v", path, err)
	}
	return nil
}

// checkTokenSeal 检查令牌封存：leave 把 node.token 改名为 <TokenFile>.leaving
// 作为启动准入撤销，见到封存文件即拒绝上线。查询故障 fail loud。
func checkTokenSeal(cfg *node.NodeConfigFile) error {
	return checkLeavingPresent(cfg.TokenFile + node.NodeTokenLeavingSuffix)
}

// checkDataDirSeal 无 --config、显式 --data-dir 的封存路径。
func checkDataDirSeal(dataDir string) error {
	return checkLeavingPresent(filepath.Join(dataDir, node.NodeTokenFilename) + node.NodeTokenLeavingSuffix)
}

// admissionDenial 把字节 0 占用包装成可见的拒绝标记；其他错误原样透传。
func admissionDenial(err error) error {
	if errors.Is(err, errNodeLockHeld) {
		return fmt.Errorf("node-admission-denied: %w", err)
	}
	return err
}
