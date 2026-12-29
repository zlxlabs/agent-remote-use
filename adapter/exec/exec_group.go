package exec

import (
	"context"
	"errors"

	"github.com/zlxlabs/agent-remote-use/internal/proctree"
)

// leaseStarter pairs a retained starter with the process record it published.
type leaseStarter struct {
	starter  procStarter
	procPath string
}

// groupKeeper is implemented by the Linux starter: it observes the leader's
// exit without reaping it, so the process group number stays reserved and the
// members that survive the call stay verifiable until the lease ends.
type groupKeeper interface {
	ObserveExit() error
	Status() (exitCode int, signal string)
	HasLiveMembers(context.Context) (bool, error)
	CloseOut() error
}

func settleLeaseProc(procPath string, keeper groupKeeper) error {
	ctx, cancel := context.WithTimeout(context.Background(), proctree.ExitTimeout)
	defer cancel()
	live, err := keeper.HasLiveMembers(ctx)
	if err != nil || live {
		return err // Live members keep both the record and the unreaped leader.
	}
	if err := removeLeaseProc(procPath); err != nil {
		return err
	}
	return keeper.CloseOut()
}

func cleanupLeaseStarters(ctx context.Context, batch []leaseStarter) error {
	var batchErr error
	for _, s := range batch {
		if ctx.Err() != nil {
			batchErr = errors.Join(batchErr, ctx.Err())
			break
		}
		if err := s.starter.Cleanup(ctx); err != nil {
			batchErr = errors.Join(batchErr, err)
			continue
		}
		// The group is empty now: the record must not outlive it.
		if err := removeLeaseProc(s.procPath); err != nil {
			batchErr = errors.Join(batchErr, err)
			continue
		}
		if keeper, ok := s.starter.(groupKeeper); ok {
			batchErr = errors.Join(batchErr, keeper.CloseOut())
		}
	}
	return batchErr
}

// abortStartedCall 收尾被中止的调用（身份发布失败或回收抢跑）：组已证明为空
// 后先删进程记录，再释放启动句柄。Linux 的 leader 没被 cmd.Wait 回收，且
// retained 让 Release() 不再兜底，必须由 CloseOut 一并关掉 pidfd 与 /proc
// 身份两个 fd（#449 C6）；其他平台由 cmd.Wait 回收。Wait 的错误照旧丢弃：
// 被终止的进程本来就以非零状态退出，那不是调用结果。
func abortStartedCall(procPath string, starter procStarter, wait func() error) error {
	keeper, keepsLeader := starter.(groupKeeper)
	if !keepsLeader {
		_ = wait()
	}
	if err := removeLeaseProc(procPath); err != nil {
		return err
	}
	if keepsLeader {
		return keeper.CloseOut()
	}
	return nil
}
