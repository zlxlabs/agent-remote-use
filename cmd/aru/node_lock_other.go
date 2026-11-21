//go:build !windows

package main

import (
	"errors"
	"time"
)

// 非 Windows 没有 node.lock 机制（#303 只改 Windows 生命周期；darwin/linux
// 的 leave/join 行为不变）。这些桩不该被调用：node 包仅 windows 流程读注入
// 的锁原语，而注入只在 windows 分支发生。任何调用都是接线错误，fail loud。

const nodeLockFilename = "node.lock"

// errNodeLockHeld 与 Windows 侧同名同义：main.go 的准入判别共用；本平台
// 不会被置为真（无锁机制），仅当锁原语被误调用时随错误返回路径出现。
var errNodeLockHeld = errors.New("node.lock held by another node process")

func acquireNodeLock(dataDir string) (func() error, error) {
	return nil, errors.New("node.lock is a windows-only mechanism (called on " + dataDir + ")")
}

var waitNodeLockRelease = func(dataDir string, deadline time.Time) error {
	return errors.New("node.lock is a windows-only mechanism (called on " + dataDir + ")")
}

var acquireNodeLockWait = func(dataDir string, deadline time.Time) (func() error, error) {
	return nil, errors.New("node.lock is a windows-only mechanism (called on " + dataDir + ")")
}

func windowsSystemDir() (string, error) { return "", nil }
