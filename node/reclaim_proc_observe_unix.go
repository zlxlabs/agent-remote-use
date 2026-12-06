//go:build !windows

package node

import (
	"context"
	"fmt"

	execadapter "github.com/zlxlabs/agent-remote-use/adapter/exec"
)

// observeProcessGroupLive 用 ps 观察进程组是否还有可运行成员。
// 组仍存在时 PGID 不会被复用，判空本身是安全且 fail-closed 的；本函数不发信号。
func observeProcessGroupLive(ctx context.Context, pgid int) (bool, error) {
	if pgid <= 0 {
		return false, fmt.Errorf("invalid process group %d", pgid)
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return execadapter.ProcessGroupHasLiveMembers(pgid)
}
