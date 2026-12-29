//go:build !windows

package exec

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"syscall"
	"time"

	"github.com/zlxlabs/agent-remote-use/internal/proctree"
)

// Zombie members are ignored because they cannot execute and may be waiting for PID 1.
func waitProcessGroup(ctx context.Context, pgid int) error {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		live, err := processGroupHasLiveMembers(ctx, pgid)
		if err != nil || !live {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for process group %d: %w", pgid, ctx.Err())
		case <-ticker.C:
		}
	}
}

// 孤立的进程组以 leader 的 PID 命名；Linux 额外持有 leader 的 pidfd。
type posixProcStarter struct {
	pid      int
	leader   *os.File
	identity *os.Root
	mu       sync.Mutex
	// Linux：登记给租约清理后句柄不随调用结束关闭，僵尸 leader 直到
	// 租约结束才回收，进程组号在此期间不可被复用。
	retained bool
	released bool
	exitCode int
	signal   string
}

func (p *posixProcStarter) beforeStart(cmd *exec.Cmd) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return nil
}

// retainForLease 报告 starter 是否交给租约持有。Linux 把 leader 身份留到
// 租约结束（组内成员要活到回收），其他平台没有可证明的成员身份，调用结束
// 即释放。
func (p *posixProcStarter) retainForLease() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	p.mu.Lock()
	p.retained = true
	p.mu.Unlock()
	return true
}

func (p *posixProcStarter) signalOf(ps *os.ProcessState) string {
	ws, ok := ps.Sys().(syscall.WaitStatus)
	if ok && ws.Signaled() {
		return ws.Signal().String()
	}
	return ""
}

func ProcessGroupHasLiveMembers(pgid int) (bool, error) {
	return proctree.ProcessGroupHasLiveMembers(pgid)
}

func processGroupHasLiveMembers(ctx context.Context, pgid int) (bool, error) {
	return proctree.ProcessGroupHasLiveMembersContext(ctx, pgid)
}
