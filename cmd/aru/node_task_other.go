//go:build !windows

package main

import (
	"context"
	"errors"
)

// 任务模式仅由 Windows 计划任务动作触发；其他平台显式拒绝，手工路径不变。
func startTaskRun(dataDir string) (context.Context, error) {
	return nil, errors.New("--from-task is only supported on windows")
}
