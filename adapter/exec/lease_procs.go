package exec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

// ObserveOnlyLeaseProcJSON 是 darwin 进程记录的唯一编码。节点回收按同样的
// mode/pgid 字段消费；改字段名会让回收认不出观察记录。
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

// reserveLeaseProc 发布启动意图（空文件）。节点若在 Start 与身份发布间退出，
// 回收看见未完成的记录会隔离，不会把可能仍活着的进程当作不存在。
func (a *Adapter) reserveLeaseProc(leaseID, dispatchID string) (string, error) {
	if (runtime.GOOS != "linux" && runtime.GOOS != "darwin") || a.DataDir == "" {
		return "", nil
	}
	dir := filepath.Join(a.DataDir, "leases", leaseID, "procs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, dispatchID+".json")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	return path, f.Close()
}

// publishLeaseProc 在 leader 尚未被 Wait 回收时取得身份，并原子替换启动意图。
// 临时文件放在租约目录而非记录目录，异常退出时只有意图参与回收。
// darwin 没有跨重启可证明的组身份，发布的是显式观察记录
// {"mode":"observe_only","pgid":<pid>}：回收只判空。组仍在时 PGID 不会被复用，
// 绝不凭数值跨重启杀进程组。
func publishLeaseProc(path string, starter procStarter) error {
	if path == "" {
		return nil
	}
	content := starter.leaseProcJSON()
	if content == "" {
		return errors.New("cannot identify started process")
	}
	f, err := os.CreateTemp(filepath.Dir(filepath.Dir(path)), ".proc-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.WriteString(content)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// finishLeaseProc is called only after a successful wait/cleanup. Linux has
// already confirmed exit while the leader identity was pinned. On macOS a
// live group leaves an intent behind for the node's fail-closed reclaim.
func finishLeaseProc(path string, starter procStarter) error {
	if path == "" {
		return nil
	}
	if observer, ok := starter.(interface {
		groupEmpty(context.Context) (bool, error)
	}); ok {
		ctx, cancel := context.WithTimeout(context.Background(), processExitTimeout)
		defer cancel()
		empty, err := observer.groupEmpty(ctx)
		if err != nil || !empty {
			return err
		}
	}
	return removeLeaseProc(path)
}

func removeLeaseProc(path string) error {
	if path != "" {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove process record: %w", err)
		}
	}
	return nil
}
