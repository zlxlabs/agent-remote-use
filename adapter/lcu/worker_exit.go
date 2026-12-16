package lcu

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// LCU 上游不响应 stdin 关闭时必须能强杀：节点回收与管理员 clear 都排在这条
// 路径上，无限等待会把回收链与 clear 一起锁死到重启节点（#449 C2）。
const (
	// workerExitGrace 是关闭 stdin 之后等待 LCU 退出的宽限期。
	workerExitGrace = 3 * time.Second
	// workerKillGrace 是 SIGKILL 之后等待退出确认的时限。它和 workerExitGrace
	// 之和落在节点单步回收预算内：等不到就如实报错，绝不无限挂起。
	workerKillGrace = 2 * time.Second
)

func (w *lcuWorker) publishExit(err error) {
	w.exitMu.Lock()
	w.waitErr = err
	w.unexpectedExit = !w.intentional
	close(w.wait)
	w.exitMu.Unlock()
}

func (w *lcuWorker) reportExit(leaseID string, onLost func(resource, leaseID string)) {
	<-w.wait
	if w.unexpectedExit {
		onLost(resourceName, leaseID)
	}
}

func (w *lcuWorker) markIntentional() error {
	w.exitMu.Lock()
	defer w.exitMu.Unlock()
	// Signal(0) sends no signal. Go's process handle reports ErrProcessDone
	// by the time Wait returns, even if the waiter hasn't published the exit.
	// A successful check claims intentional close before exit publication;
	// holding exitMu lets the waiter see that claim even if it reaps meanwhile.
	err := w.cmd.Process.Signal(syscall.Signal(0))
	if err == nil {
		w.intentional = true
		return nil
	}
	if errors.Is(err, os.ErrProcessDone) {
		return nil
	}
	return fmt.Errorf("check lcu process before close: %w", err)
}

// close 关闭 stdin 后等 worker 退出；宽限期内不退出就强杀，再等退出确认。
// SIGKILL 只投给 launcher：worker 与节点同进程组，杀组会连节点一起杀。
func (w *lcuWorker) close() error {
	ctx, cancel := context.WithTimeout(context.Background(), workerExitGrace+workerKillGrace)
	defer cancel()
	return w.closeContext(ctx)
}

func (w *lcuWorker) closeContext(ctx context.Context) error {
	if err := w.markIntentional(); err != nil {
		return err
	}
	if err := w.stdin.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
		return err
	}
	grace := workerExitGrace
	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining/2 < grace {
			grace = remaining / 2
		}
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-w.wait:
		if w.waitErr != nil {
			return fmt.Errorf("lcu exited unsuccessfully: %w", w.waitErr)
		}
		return nil
	case <-ctx.Done():
		return fmt.Errorf("waiting for lcu worker exit: %w", ctx.Err())
	case <-timer.C:
	}
	if err := w.cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("kill unresponsive lcu worker: %w", err)
	}
	select {
	case <-w.wait:
		proto.Log("-", "-", "-", fmt.Sprintf("lcu worker ignored stdin close; killed process %d", w.cmd.Process.Pid))
		return nil
	case <-ctx.Done():
		return fmt.Errorf("waiting for killed lcu worker: %w", ctx.Err())
	}
}
