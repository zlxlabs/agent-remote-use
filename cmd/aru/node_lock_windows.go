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

// node.lock：本数据目录专用的单实例与退出证明锁（#303）。节点在读取配置/
// 令牌与任何网络动作之前对 0..0 字节区间取独占即时锁并终身持有（进程退出
// 由内核释放；句柄不可继承，子进程不持有锁——真机矩阵第 5 项验证）。join/
// leave 用同一文件做限时探针：拿到锁即证明所有持锁节点已退出；leave 持锁
// 完成派生任务与材料删除后再释放。锁被占是「另一个节点进程活着」的阳性
// 证据，与系统调用故障分态，不得互相冒充。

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

// acquireNodeLock 独占即时取锁：成功返回 release（解锁并关句柄），锁被占
// 返回 errNodeLockHeld，文件/系统调用故障原样上抛。
func acquireNodeLock(dataDir string) (func() error, error) {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("create node data dir %s: %w", dataDir, err)
	}
	path := nodeLockFilePath(dataDir)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	ol := new(windows.Overlapped)
	err = windows.LockFileEx(windows.Handle(f.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, ol)
	if err != nil {
		f.Close()
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, errNodeLockHeld
		}
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return func() error {
		unlockErr := windows.UnlockFileEx(windows.Handle(f.Fd()), 0, 1, 0, ol)
		closeErr := f.Close()
		return errors.Join(unlockErr, closeErr)
	}, nil
}

// waitNodeLockRelease 轮询探针：锁空闲（拿到即放）返回 nil，截止仍被占
// 返回 errNodeLockHeld，系统调用故障原样上抛。join 停旧用它证明旧节点退出。
// 包级变量便于 leave/join 测试替换注入（用完恢复）。
var waitNodeLockRelease = func(dataDir string, deadline time.Time) error {
	for {
		release, err := acquireNodeLock(dataDir)
		if err == nil {
			return release()
		}
		if !errors.Is(err, errNodeLockHeld) {
			return err
		}
		if !time.Now().Before(deadline) {
			return errNodeLockHeld
		}
		time.Sleep(nodeLockPollInterval)
	}
}

// acquireNodeLockWait 限时等待并保持持有（release 归调用方）：leave 卸载
// 在持锁状态下删除派生任务与材料，挡住窗口内复活的手工节点。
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
