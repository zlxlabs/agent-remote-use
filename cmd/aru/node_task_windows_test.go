//go:build windows

package main

import (
	"strings"
	"testing"
	"time"
)

// 锁 task-parent-unavailable 可见性（仅 Windows 可执行，真机证据随组合交付）。
func TestVerifyTaskParentFacts(t *testing.T) {
	conhost := `C:\Windows\System32\conhost.exe`
	self := taskParentFacts{PID: 4242, Image: conhost, Created: time.Unix(1000, 0), Session: 2}
	bad := []taskParentFacts{
		{PID: 1, Image: conhost, Created: time.Unix(1000, 0), Session: 2},
		{PID: 1, Image: `C:\Windows\System32\cmd.exe`, Created: time.Unix(999, 0), Session: 2},
		{PID: 1, Image: conhost, Created: time.Unix(999, 0), Session: 3},
	}
	for _, parent := range bad {
		if err := verifyTaskParentFacts(parent, self, conhost); err == nil || !strings.Contains(err.Error(), taskParentUnavailable) {
			t.Fatalf("parent %+v: err = %v, want %q marker", parent, err, taskParentUnavailable)
		}
	}
	good := taskParentFacts{PID: 4241, Image: conhost, Created: time.Unix(999, 0), Session: 2}
	if err := verifyTaskParentFacts(good, self, conhost); err != nil {
		t.Fatalf("valid conhost parent must pass: %v", err)
	}
}
