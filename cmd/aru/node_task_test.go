//go:build !windows

package main

import (
	"strings"
	"testing"
)

// 非 Windows 平台拒绝任务模式：开关只由 Windows 计划任务动作注入（锁定决
// 策），Linux/macOS 手工路径保持原样。去掉 stub 的拒绝时本测试变红。
func TestStartTaskRunRequiresWindows(t *testing.T) {
	ctx, watch, err := startTaskRun(t.TempDir())
	if ctx != nil || watch != nil {
		t.Fatalf("ctx=%v, watch non-nil; want nil on non-windows", ctx)
	}
	if err == nil || !strings.Contains(err.Error(), "windows") {
		t.Fatalf("err = %v, want windows-only rejection", err)
	}
}
