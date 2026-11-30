package lcu

import (
	"errors"
	"fmt"
	"os"
	"syscall"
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

func (w *lcuWorker) close() error {
	if err := w.markIntentional(); err != nil {
		return err
	}
	if err := w.stdin.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
		return err
	}
	<-w.wait
	if w.waitErr != nil {
		return fmt.Errorf("lcu exited unsuccessfully: %w", w.waitErr)
	}
	return nil
}
