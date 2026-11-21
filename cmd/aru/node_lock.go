package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/zlxlabs/agent-remote-use/node"
)

// node.lock 与令牌封存准入（#303）。锁实现（LockFileEx）与系统目录解析在
// 平台专属文件；本文件承载跨平台可测的准入判定：锁被占与令牌封存都是
// 「拒绝上线」的阳性证据，系统调用故障原样上抛不冒充阴性。检查顺序由
// main.go 编排：准入锁（读配置/令牌与网络之前）→ 读配置 → 封存检查 →
// 读令牌。

// checkTokenSeal 检查令牌封存：leave 把 node.token 改名为 <TokenFile>.leaving
// 作为启动准入撤销，见到封存文件即拒绝上线，迟到实例读不到有效令牌、不联网。
// 封存文件状态查询故障（权限等）fail loud，不当无封存。
func checkTokenSeal(cfg *node.NodeConfigFile) error {
	leavingPath := cfg.TokenFile + node.NodeTokenLeavingSuffix
	if _, err := os.Stat(leavingPath); err == nil {
		return fmt.Errorf("node-admission-denied: admission token revoked (%s present)", filepath.Base(leavingPath))
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("stat %s: %v", leavingPath, err)
	}
	return nil
}

// admissionDenial 把锁占用包装成可见的拒绝标记；其他错误原样透传
// （fail loud，不冒充阴性）。errors.Is(err, errNodeLockHeld) 由平台实现保障。
func admissionDenial(err error) error {
	if errors.Is(err, errNodeLockHeld) {
		return fmt.Errorf("node-admission-denied: %w", err)
	}
	return err
}
