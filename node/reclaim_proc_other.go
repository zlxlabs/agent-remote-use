//go:build !linux

package node

import (
	"context"
	"fmt"
)

// procStartTime 在非 Linux 平台无法读取进程启动时间（Windows Job Object
// 归 exec 适配器卡实现）。返回 ok=false：无法确认归属时不杀，资源进隔离。
func procStartTime(pid int) (start string, running, ok bool) {
	return "", false, false
}

func terminateOwnedProcessGroup(ctx context.Context, lp leaseProc) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return killProcessGroup(lp.PID)
}

func killProcessGroup(pid int) error {
	return fmt.Errorf("cannot confirm ownership of pid %d on this platform", pid)
}
