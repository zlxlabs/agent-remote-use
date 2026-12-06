//go:build !windows

package node

import (
	"encoding/json"
	"os/exec"
	"strings"
	"syscall"
	"testing"

	execadapter "github.com/zlxlabs/agent-remote-use/adapter/exec"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// TestObserveOnlyDoesNotSignalLivePosixGroup 在真实 ps 观察下确认：活进程组
// 被判为仍有成员，且回收不向该组发信号（组在测试结束时仍活着）。
func TestObserveOnlyDoesNotSignalLivePosixGroup(t *testing.T) {
	if _, err := exec.LookPath("ps"); err != nil {
		t.Skip("ps is required to observe a real process group")
	}
	cmd := exec.Command("sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pgid := cmd.Process.Pid
	t.Cleanup(func() {
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		_, _ = cmd.Process.Wait()
	})
	live, err := execadapter.ProcessGroupHasLiveMembers(pgid)
	if err != nil || !live {
		t.Fatalf("expected live group %d before reclaim, live=%t err=%v", pgid, live, err)
	}
	dir := t.TempDir()
	h := newNodeHarness(t, dir)
	h.grant("L1", "echo", 60, 1)
	body, err := json.Marshal(observeOnlyRecord{Mode: "observe_only", PGID: pgid})
	if err != nil {
		t.Fatal(err)
	}
	writeProcRecord(t, dir, "d_real.json", body)
	got := h.runReclaim("L1", nil, proto.ReclaimRelease)
	if got.Status != proto.ReclaimQuarantine || !strings.Contains(got.Error, "still has live members") {
		t.Fatalf("reclaim = status %s err %q, want quarantine without killing the group", got.Status, got.Error)
	}
	live, err = execadapter.ProcessGroupHasLiveMembers(pgid)
	if err != nil || !live {
		t.Fatalf("group %d after reclaim live=%t err=%v; observe_only must not signal it", pgid, live, err)
	}
}
