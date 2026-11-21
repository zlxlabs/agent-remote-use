//go:build !windows

package main

import (
	"context"
	"errors"
)

// 任务模式仅由 Windows 计划任务动作触发（node.TaskRunFlag）；其他平台没有
// conhost --headless 启动链，显式拒绝，保持手工/--no-service 路径不变。
func startTaskRun(dataDir string) (context.Context, func() error, error) {
	return nil, nil, errors.New("--from-task is only supported on windows")
}
