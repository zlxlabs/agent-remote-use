//go:build linux

package exec

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/zlxlabs/agent-remote-use/internal/proctree"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestExecRejectsMissingPidfdBeforeStartingChild(t *testing.T) {
	dir := t.TempDir()
	a := New(dir)
	a.starterFactory = func() (procStarter, error) {
		return proctree.NewLinuxStarter(func(int, int) (int, error) { return -1, unix.ENOSYS })
	}
	// The shell's first action would leave evidence if it ran. It exits
	// normally even on a regression, so the test cannot leak a child itself.
	marker := filepath.Join(dir, "child-started")
	_, err := a.Invoke("exec", testParams(dir, "sh", "-c", `printf started > "$1"`, "sh", marker))
	if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("command ran without pidfd support (stat %s: %v)", marker, statErr)
	}
	if !proto.Is(err, proto.INTERNAL) || !strings.Contains(err.Error(), "kernel does not support pidfd_open") {
		t.Fatalf("exec error = %v, want explicit unsupported-kernel error", err)
	}
}

// 中止分支（身份发布失败或回收抢跑且清理成功）必须关掉 Linux 启动器持有的
// pidfd 与 /proc 身份两个 fd：retained 让 Release() 不再兜底，漏关就是每次
// 中止调用漏 2 个 fd（#449 C6）。改坏 exec.go 的中止分支（改回只删记录、
// 不 CloseOut）会红：调用前后打开的 fd 数不再相等。
func TestAbortedCallClosesStarterHandles(t *testing.T) {
	dir := t.TempDir()
	a := New(dir)
	a.starterFactory = func() (procStarter, error) {
		starter, err := proctree.NewStarter()
		if err != nil {
			return nil, err
		}
		// 身份发布失败：真实启动器已持有 leader 句柄。
		return &unidentifiedStarter{Starter: starter}, nil
	}
	before := openFDCount(t)
	for i := 0; i < 3; i++ {
		_, err := a.Invoke("exec", testParams(dir, "sh", "-c", "exit 0"))
		if !proto.Is(err, proto.INTERNAL) || !strings.Contains(err.Error(), "publish process record") {
			t.Fatalf("aborted call error = %v, want publish failure", err)
		}
	}
	if after := openFDCount(t); after != before {
		t.Fatalf("open fds %d -> %d after aborted calls, want no leak", before, after)
	}
}

// 正常返回路径同样不得漏 fd：Linux 全程用 pidfd 回收 leader，从不调 cmd.Wait，
// 所以 os.Process 在 Start 时拿到的 pidfd 必须显式释放（#449 C6）。改坏
// exec.go 的 defer Release 会红：每次调用多出一个 fd。
func TestCompletedCallClosesStarterHandles(t *testing.T) {
	dir := t.TempDir()
	a := New(dir)
	before := openFDCount(t)
	for i := 0; i < 3; i++ {
		if _, err := a.Invoke("exec", testParams(dir, "sh", "-c", "exit 0")); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	if after := openFDCount(t); after != before {
		t.Fatalf("open fds %d -> %d after completed calls, want no leak", before, after)
	}
}

// unidentifiedStarter 让身份发布失败，句柄打开与关闭仍走真实 Linux 启动器。
type unidentifiedStarter struct{ *proctree.Starter }

func (s *unidentifiedStarter) LeaseProcJSON() string { return "" }

func openFDCount(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}
