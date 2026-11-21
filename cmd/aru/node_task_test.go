//go:build !windows

package main

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
)

// 非 Windows 拒绝任务模式（stub 改为放行时变红）。
func TestStartTaskRunRequiresWindows(t *testing.T) {
	if ctx, err := startTaskRun(t.TempDir()); ctx != nil || err == nil {
		t.Fatalf("ctx=%v err=%v, want rejection error", ctx, err)
	}
	read, write, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr := os.Stderr
	os.Stderr = write
	code := runNode([]string{"run", "--from-task"})
	os.Stderr = stderr
	if err := write.Close(); err != nil {
		t.Fatal(err)
	}
	output, err := io.ReadAll(read)
	if err != nil {
		t.Fatal(err)
	}
	if err := read.Close(); err != nil {
		t.Fatal(err)
	}
	if code != 2 || !strings.Contains(string(output), "--from-task requires --config") {
		t.Fatalf("node run --from-task returned %d with stderr %q, want explicit missing-config error", code, output)
	}
}

// 真实取消 cause 锁定任务退出：正常父退出要同时是 Canceled；等待异常与适配器
// 关闭失败（含同时发生）都要可见，手工 context 的错误原样传播。
func TestTaskRunExitCode(t *testing.T) {
	waitErr := errors.New("parent wait failed")
	adapterErr := errors.New("adapter close failed")
	manualErr := errors.New("manual run failed")
	cancelled := func(cause error) context.Context {
		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(cause)
		return ctx
	}
	normalCtx := cancelled(nil)
	waitCtx := cancelled(waitErr)
	waitAndCloseCtx := cancelled(waitErr)
	composite := errors.Join(context.Canceled, adapterErr)
	cases := []struct {
		name       string
		ctx        context.Context
		runErr     error
		wantCode   int
		wantFaults []error
		wantSame   bool
	}{
		{"clean parent exit", normalCtx, context.Canceled, 0, nil, false},
		{"wait failure", waitCtx, context.Canceled, 1, []error{waitErr}, false},
		{"composite adapter close failure", normalCtx, composite, 1, []error{adapterErr}, false},
		{"wait and close failures", waitAndCloseCtx, composite, 1, []error{waitErr, adapterErr}, false},
		{"manual background error", context.Background(), manualErr, 1, []error{manualErr}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, fail := taskRunExitCode(tc.ctx, tc.runErr)
			if code != tc.wantCode {
				t.Fatalf("code = %d, want %d", code, tc.wantCode)
			}
			if tc.wantSame && fail != tc.runErr {
				t.Fatalf("fail = %v, want original error %v", fail, tc.runErr)
			}
			for _, want := range tc.wantFaults {
				if fail == nil || !errors.Is(fail, want) {
					t.Fatalf("fail = %v, want error containing %v", fail, want)
				}
			}
		})
		if tc.name == "clean parent exit" && context.Cause(tc.ctx) != context.Canceled {
			t.Fatalf("cancel(nil) cause = %v, want context.Canceled", context.Cause(tc.ctx))
		}
	}
}
