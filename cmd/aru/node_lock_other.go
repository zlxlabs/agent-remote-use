//go:build !windows

package main

import (
	"errors"
	"time"
)

// 非 Windows 不启用字节 0 的节点准入。node 包仅在 Windows 流程调用这些
// 准入锁原语，其他平台调用即为接线错误；Linux/macOS 的字节 1 锁另见
// node_lock_unix.go。

const nodeLockFilename = "node.lock"

// errNodeLockHeld 与 Windows 侧同名同义：main.go 的准入判别共用；本平台
// 不会因锁冲突而返回它（未启用字节 0 锁）。
var errNodeLockHeld = errors.New("node.lock held by another node process")

func acquireNodeLock(dataDir string) (func() error, error) {
	return nil, errors.New("node.lock is a windows-only mechanism (called on " + dataDir + ")")
}

var acquireNodeLockWait = func(dataDir string, deadline time.Time) (func() error, error) {
	return nil, errors.New("node.lock is a windows-only mechanism (called on " + dataDir + ")")
}

func windowsSystemDir() (string, error) { return "", nil }
