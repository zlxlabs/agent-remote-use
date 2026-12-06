//go:build windows

package node

import (
	"context"
	"fmt"
)

// observeProcessGroupLive 在 Windows 上没有 POSIX 进程组可观察。
// Job Object 归 exec 适配器，observe_only 记录在此平台一律 fail-closed，不发信号。
func observeProcessGroupLive(ctx context.Context, pgid int) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return false, fmt.Errorf("cannot observe process group %d on windows", pgid)
}
