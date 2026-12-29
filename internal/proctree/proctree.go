// Package proctree provides process-tree operations shared by adapters and node.
package proctree

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"sync"
	"time"
)

// ExitTimeout bounds process-tree cleanup when the caller has no reclaim deadline.
const ExitTimeout = 5 * time.Second

// ProcessTree manages a command that is reaped by cmd.Wait independently of cleanup.
type ProcessTree struct {
	starter *Starter
	done    chan struct{}
	waitErr error

	closeOnce sync.Once
	closeErr  error
}

// StartProcessTree starts an isolated process group on Unix or Job Object on Windows.
func StartProcessTree(cmd *exec.Cmd) (*ProcessTree, error) {
	starter, err := NewStarter()
	if err != nil {
		return nil, err
	}
	if err := starter.BeforeStart(cmd); err != nil {
		starter.Release()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		starter.Release()
		return nil, err
	}
	if err := starter.AfterStart(cmd); err != nil {
		_ = cmd.Process.Kill()
		waitErr := cmd.Wait()
		ctx, cancel := context.WithTimeout(context.Background(), ExitTimeout)
		defer cancel()
		cleanupErr := starter.Cleanup(ctx)
		starter.Release()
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

// Close terminates the tree and confirms its exit before releasing its handles.
func (p *ProcessTree) Close() error {
	p.closeOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), ExitTimeout)
		defer cancel()
		p.closeErr = errors.Join(p.starter.Cleanup(ctx), waitTreeLeader(ctx, p.done))
		p.starter.Release()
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

// ObserveOnlyLeaseProcJSON encodes the macOS process record consumed by node reclaim.
func ObserveOnlyLeaseProcJSON(pgid int) (string, error) {
	if pgid <= 0 {
		return "", fmt.Errorf("observe_only process group %d", pgid)
	}
	b, err := json.Marshal(struct {
		Mode string `json:"mode"`
		PGID int    `json:"pgid"`
	}{Mode: "observe_only", PGID: pgid})
	if err != nil {
		return "", err
	}
	return string(b), nil
}
