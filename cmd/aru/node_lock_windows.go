//go:build windows

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/windows"
)

// node.lock：本数据目录专用的单实例、退出证明与管理互斥锁（#303）。
// 节点对字节 0 取独占即时锁，release 闭包放包级引用防 GC，不显式 Unlock/
// Close，由进程 rundown 内核释放（P-EXIT：LockFileEx 可能先于进程句柄
// signaled）。join/leave 对字节 1 立即取锁（冲突 node-lifecycle-busy，不等待）。
// StopAndLock 仍限时等待字节 0 证明节点退出。句柄不可继承。

// nodeLockFilename 与 nodeLockPollInterval 是锁机制的共享常量；leave 的
// 材料清理也按它删锁文件。
const (
	nodeLockFilename     = "node.lock"
	nodeLockPollInterval = 50 * time.Millisecond
)

// errNodeLockHeld 表示锁被其他进程持有（等待超时或即时占用）；与加锁的
// 系统调用故障分态。
var errNodeLockHeld = errors.New("node.lock held by another node process")

func nodeLockFilePath(dataDir string) string {
	return filepath.Join(dataDir, nodeLockFilename)
}

func init() {
	acquireLifecycleLock = acquireLifecycleLockWindows
	holdNodeAdmissionLock = holdNodeAdmissionLockWindows
	recheckTaskParentAfterLock = recheckTaskParentWindows
}

func acquireNodeLock(dataDir string) (func() error, error) {
	return acquireNodeLockAt(dataDir, nodeLockOffsetNode)
}

func acquireNodeLockAt(dataDir string, offset uint32) (func() error, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("create node data dir %s: %w", dataDir, err)
	}
	path := nodeLockFilePath(dataDir)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	ol := &windows.Overlapped{Offset: offset}
	err = windows.LockFileEx(windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, ol)
	if err != nil {
		f.Close()
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, errNodeLockHeld
		}
		return nil, fmt.Errorf("lock %s offset %d: %w", path, offset, err)
	}
	return func() error {
		unlockErr := windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, ol)
		closeErr := f.Close()
		return errors.Join(unlockErr, closeErr)
	}, nil
}

func acquireLifecycleLockWindows(dataDir string) (func() error, error) {
	release, err := acquireNodeLockAt(dataDir, nodeLockOffsetLifecycle)
	if errors.Is(err, errNodeLockHeld) {
		return nil, errLifecycleBusy
	}
	return release, err
}

func holdNodeAdmissionLockWindows(dataDir string) error {
	release, err := acquireNodeLock(dataDir)
	if err != nil {
		return err
	}
	heldNodeLockRelease = release
	return nil
}

// acquireNodeLockWait 限时等待并保持持有（release 归调用方）：leave 卸载
// 与 join 换代在持锁状态下改材料，挡住窗口内复活的手工节点。
var acquireNodeLockWait = func(dataDir string, deadline time.Time) (func() error, error) {
	for {
		release, err := acquireNodeLock(dataDir)
		if err == nil {
			return release, nil
		}
		if !errors.Is(err, errNodeLockHeld) {
			return nil, err
		}
		if !time.Now().Before(deadline) {
			return nil, errNodeLockHeld
		}
		time.Sleep(nodeLockPollInterval)
	}
}

// windowsSystemDir 返回任务动作 conhost 的系统目录来源，与节点父身份校验
// 同源走 Win32 GetSystemDirectory（#303 独立审查 F4：不再从 %SystemRoot%
// 拼接，环境变量与真实系统目录可能不一致）；API 故障原样上抛（fail loud，
// 不静默回退到猜测值），由调用方报告退出。非 Windows 的桩返回空串，node
// 侧用缺省 C:\Windows\System32。
func windowsSystemDir() (string, error) {
	return windows.GetSystemDirectory()
}
