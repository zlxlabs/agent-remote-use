//go:build !windows

package main

import (
	"context"
	"errors"
	"testing"
)

// 非 Windows 拒绝任务模式（stub 改为放行时变红）。
func TestStartTaskRunRequiresWindows(t *testing.T) {
	if ctx, err := startTaskRun(t.TempDir()); ctx != nil || err == nil {
		t.Fatalf("ctx=%v err=%v, want rejection error", ctx, err)
	}
}

// 任务模式退出码反例：纯 Canceled（父退出、清理成功）→ 0；等待异常与复合
// 错误（errors.Is 会误判成正常退出）→ 非零可见。
func TestTaskRunExitCode(t *testing.T) {
	adapterErr := errors.New("adapter close failed")
	composite := errors.Join(context.Canceled, adapterErr)
	cases := []struct {
		name      string
		runErr    error
		cause     error
		wantCode  int
		wantFault error
	}{
		{"clean parent exit", context.Canceled, nil, 0, nil},
		{"wait failure", context.Canceled, adapterErr, 1, adapterErr},
		{"composite adapter close failure", composite, nil, 1, composite},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, fail := taskRunExitCode(tc.runErr, tc.cause)
			if code != tc.wantCode {
				t.Fatalf("code = %d, want %d", code, tc.wantCode)
			}
			if tc.wantFault == nil {
				return
			}
			if fail == nil || !errors.Is(fail, tc.wantFault) || fail == context.Canceled {
				t.Fatalf("fail = %v, want visible non-cancel error %v", fail, tc.wantFault)
			}
		})
	}
}
