//go:build windows

package main

import (
	"strings"
	"testing"
	"time"
)

// 锁死失败可见性字面量：父进程身份判定的每类失败都必须带
// task-parent-unavailable；合法 conhost 父进程事实放行。判定在 Windows
// 真机上运行（Linux CI 不编译本文件），真机验收由产品候选后续卡完成。
func TestVerifyTaskParentFacts(t *testing.T) {
	conhost := `C:\Windows\System32\conhost.exe`
	self := taskParentFacts{PID: 4242, Image: conhost, Created: time.Unix(1000, 0), Session: 2}
	cases := []struct {
		name   string
		mutate func(p taskParentFacts) taskParentFacts
	}{
		{"no parent", func(p taskParentFacts) taskParentFacts { p.PID = 0; return p }},
		{"parent not older than self", func(p taskParentFacts) taskParentFacts { p.Created = time.Unix(1000, 0); return p }},
		{"foreign image", func(p taskParentFacts) taskParentFacts { p.Image = `C:\Windows\System32\cmd.exe`; return p }},
		{"session mismatch", func(p taskParentFacts) taskParentFacts { p.Session = 3; return p }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := verifyTaskParentFacts(tc.mutate(self), self, conhost)
			if err == nil || !strings.Contains(err.Error(), taskParentUnavailable) {
				t.Fatalf("err = %v, want %q marker", err, taskParentUnavailable)
			}
		})
	}
	parent := taskParentFacts{PID: 4241, Image: conhost, Created: time.Unix(999, 0), Session: 2}
	if err := verifyTaskParentFacts(parent, self, conhost); err != nil {
		t.Fatalf("valid conhost parent must pass, got %v", err)
	}
}
