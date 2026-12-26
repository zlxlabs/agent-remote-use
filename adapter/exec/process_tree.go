package exec

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sync"
)

// ProcessTree 暴露进程树控制给需要维持长生命周期上游实例的适配器。
// exec 的调用路径仍使用同一 procStarter 实现；ego 是该控制能力的第二个消费者。
type ProcessTree struct {
	starter procStarter
	done    chan struct{}
	waitErr error

	closeOnce sync.Once
	closeErr  error
}

// StartProcessTree 启动一个独立进程树，Unix 使用进程组、Windows 使用 Job Object。
func StartProcessTree(cmd *exec.Cmd) (*ProcessTree, error) {
	starter, err := newProcStarter()
	if err != nil {
		return nil, err
	}
	if err := starter.beforeStart(cmd); err != nil {
		starter.release()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		starter.release()
		return nil, err
	}
	if err := starter.afterStart(cmd); err != nil {
		_ = cmd.Process.Kill()
		waitErr := cmd.Wait()
		ctx, cancel := context.WithTimeout(context.Background(), processExitTimeout)
		defer cancel()
		cleanupErr := starter.cleanup(ctx)
		starter.release()
		return nil, errors.Join(err, waitErr, cleanupErr)
	}
	tree := &ProcessTree{starter: starter, done: make(chan struct{})}
	go func() {
		tree.waitErr = cmd.Wait()
		close(tree.done)
	}()
	return tree, nil
}

func (p *ProcessTree) Done() <-chan struct{} { return p.done }

func (p *ProcessTree) WaitErr() error {
	<-p.done
	return p.waitErr
}

// Close 终止并确认进程树退出，再释放 Windows Job Object。
func (p *ProcessTree) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), processExitTimeout)
	defer cancel()
	return p.closeContext(ctx)
}

func (p *ProcessTree) closeContext(ctx context.Context) error {
	p.closeOnce.Do(func() {
		p.closeErr = errors.Join(p.starter.cleanup(ctx), waitTreeLeader(ctx, p.done))
		p.starter.release()
	})
	return p.closeErr
}

func waitTreeLeader(ctx context.Context, done <-chan struct{}) error {
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("waiting for process tree leader: %w", ctx.Err())
	}
}
