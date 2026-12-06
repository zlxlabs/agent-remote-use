package node

import (
	"context"
	"fmt"
)

// rejectUnpublishedProcRecord 把 0 字节启动意图保持为 fail-closed。
// 崩溃在 Start 与身份发布之间，或历史 macOS 残留，都没有可观察的进程组号，不能当作已清理。
func rejectUnpublishedProcRecord(path string, b []byte) error {
	if len(b) != 0 {
		return nil
	}
	return fmt.Errorf("unreadable process record %s: empty startup intent (incomplete publish or legacy darwin record)", path)
}

// processGroupObserver 报告进程组是否仍有可运行成员。测试替换它以锁死
// observe_only 的每条分支；生产实现按平台提供（Unix 观察 ps，Windows 拒绝）。
// 第二个消费者是本文件的 terminateObserveOnlyProc：判空与测试注入共用这一处。
var processGroupObserver = func(ctx context.Context, pgid int) (live bool, err error) {
	return observeProcessGroupLive(ctx, pgid)
}

// terminateObserveOnlyProc 只观察、不发信号。组已空视为已清理并放行；
// 组仍有活成员、观察失败、未知 mode 或 pgid 非法一律 fail-closed 隔离。
// 跨重启没有可证明的组身份，绝不盲杀进程组。
func terminateObserveOnlyProc(ctx context.Context, path string, lp leaseProc) error {
	if lp.Mode != "observe_only" {
		return fmt.Errorf("process record %s: unknown process record mode %q (observe_only is the only non-empty mode; not killed)", path, lp.Mode)
	}
	if lp.PGID <= 0 {
		return fmt.Errorf("incomplete process identity in %s: observe_only pgid %d", path, lp.PGID)
	}
	live, err := processGroupObserver(ctx, lp.PGID)
	if err != nil {
		return fmt.Errorf("process record %s: observe process group %d: %w", path, lp.PGID, err)
	}
	if live {
		return fmt.Errorf("process record %s: process group %d still has live members (observe_only; not killed)", path, lp.PGID)
	}
	return nil
}
