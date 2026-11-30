package exec

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

// reserveLeaseProc 发布启动意图（空文件）。节点若在 Start 与身份发布间退出，
// 回收看见未完成的记录会隔离，不会把可能仍活着的进程当作不存在。
func (a *Adapter) reserveLeaseProc(leaseID, dispatchID string) (string, error) {
	if runtime.GOOS != "linux" || a.DataDir == "" {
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

func removeLeaseProc(path string) error {
	if path != "" {
		if err := os.Remove(path); err != nil {
			return fmt.Errorf("remove process start intent: %w", err)
		}
	}
	return nil
}
