package exec

import (
	"errors"
	"os/exec"
	"sync"
	"time"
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
		cleanupErr := starter.cleanup()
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

func (p *ProcessTree) Terminate() error { return p.starter.terminate() }

// Close 终止并确认进程树退出，再释放 Windows Job Object。
func (p *ProcessTree) Close() error {
	p.closeOnce.Do(func() {
		p.closeErr = errors.Join(p.starter.cleanup(), waitTreeLeader(p.done))
		p.starter.release()
	})
	return p.closeErr
}

func waitTreeLeader(done <-chan struct{}) error {
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	select {
	case <-done:
		return nil
	case <-timer.C:
		return errors.New("timed out waiting for process tree leader")
	}
}
