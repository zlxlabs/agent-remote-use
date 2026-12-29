package exec

import (
	"fmt"
	"os"
	"os/exec"
	"testing"

	"github.com/zlxlabs/agent-remote-use/internal/proctree"
)

// Pin the actual bytes published from a macOS starter, not just the encoder.
func TestDarwinPublishesObserveOnlyProcessRecord(t *testing.T) {
	a := New(t.TempDir())
	record, err := a.reserveLeaseProc("L1", "d_1")
	must(t, err)
	starter, err := proctree.NewStarter()
	must(t, err)
	defer starter.Release()
	cmd := exec.Command("/bin/sleep", "30")
	must(t, starter.BeforeStart(cmd))
	must(t, cmd.Start())
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	must(t, starter.AfterStart(cmd))
	must(t, publishLeaseProc(record, starter))
	got, err := os.ReadFile(record)
	must(t, err)
	want := fmt.Sprintf(`{"mode":"observe_only","pgid":%d}`, cmd.Process.Pid)
	if string(got) != want {
		t.Fatalf("published record = %q, want %q", got, want)
	}
}
