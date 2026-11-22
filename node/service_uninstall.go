package node

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

// 服务卸载编排。Windows 分支承担 leave 的「停止 + 证明退出 + 删除」三段：
// 只读核验通过才 /End；限时取得 node.lock（LockAcquire 注入，真实实现持锁
// 返回 release）才允许删除——锁是唯一阳性退出证明。系统任务是否在册由
// 锁内重查决定 /Delete，本地 XML 副本只决定是否删文件（#303 F2）。
// darwin/linux 沿用原路径，行为不变。
//
// ServiceUninstallOptions 收拢卸载服务所需的平台与命令出口；测试注入命令
// 执行器与锁原语，断言实际 argv 与时序，不在测试机停止真实服务。
type ServiceUninstallOptions struct {
	Goos    string
	HomeDir string
	DataDir string
	Runner  CommandRunner
	UID     int
	// ConfigPath 是 node.json 绝对路径：windows 用它派生任务名并做归属核验。
	// windows 流程必填（nil 值报错不猜测），darwin/linux 不读。
	ConfigPath string
	// LockAcquire 限时取得 <dataDir>/node.lock 并保持，返回 release；超时
	// 或失败报错。windows 流程必填（退出证明不可跳过），darwin/linux 不读。
	// cmd/aru 注入真实锁实现；测试注入可控 fake。
	LockAcquire func(dataDir string, deadline time.Time) (release func() error, err error)
	// StopDeadline 压缩等待窗口（测试注入）；0 用默认 30s。
	StopDeadline time.Duration
	// Cleanup 在持锁删除系统任务与本地副本之后、release 之前调用。leave
	// 传入 .leaving 与 config 删除，使文件清理由 cmd/aru 持有却落在 node
	// 包的锁窗口内；darwin/linux 不读。
	Cleanup func() error
}

// UninstallNodeService 停止并删除 aru join 安装的持久服务定义。定义文件不
// 存在表示该节点以 --no-service 运行或服务已卸载，此时不发外部命令。
func UninstallNodeService(opts ServiceUninstallOptions) error {
	goos := opts.Goos
	if goos == "" {
		goos = runtime.GOOS
	}
	runner := opts.Runner
	if runner == nil {
		runner = execCommandRunner{}
	}
	switch goos {
	case "darwin":
		home := opts.HomeDir
		if home == "" {
			var err error
			home, err = os.UserHomeDir()
			if err != nil {
				return err
			}
		}
		path := filepath.Join(home, "Library", "LaunchAgents", nodeServiceLabel+".plist")
		exists, err := installedServiceDefinitionExists(path)
		if err != nil || !exists {
			return err
		}
		uid := opts.UID
		if uid == 0 {
			uid = os.Getuid()
		}
		if _, err := runner.Run("launchctl", "bootout", fmt.Sprintf("gui/%d", uid), path); err != nil {
			return fmt.Errorf("unload launchd service: %w", err)
		}
		return os.Remove(path)
	case "windows":
		return uninstallNodeServiceWindows(opts, runner)
	case "linux":
		home := opts.HomeDir
		if home == "" {
			var err error
			home, err = os.UserHomeDir()
			if err != nil {
				return err
			}
		}
		path := filepath.Join(home, ".config", "systemd", "user", nodeServiceName+".service")
		exists, err := installedServiceDefinitionExists(path)
		if err != nil || !exists {
			return err
		}
		if _, err := runner.Run("systemctl", "--user", "disable", "--now", nodeServiceName+".service"); err != nil {
			return fmt.Errorf("stop and disable systemd user service: %w", err)
		}
		if err := os.Remove(path); err != nil {
			return err
		}
		if _, err := runner.Run("systemctl", "--user", "daemon-reload"); err != nil {
			return fmt.Errorf("reload systemd user units: %w", err)
		}
		return nil
	default:
		return fmt.Errorf("unsupported platform %s", goos)
	}
}

// StopAndLockWindowsNode 在册才 /End，限时取锁并持有，锁内重查系统归属。
// 重查失败必须 release 后上抛。调用方只用返回的归属决定 /Delete，不得用
// 本地副本。join 下一卡迁移到此原语后删除 StopWindowsNodeForJoin。
func StopAndLockWindowsNode(runner CommandRunner, configPath, dataDir string, lockAcquire func(dataDir string, deadline time.Time) (func() error, error), deadline time.Duration) (*WindowsTaskOwnership, func() error, error) {
	if configPath == "" {
		return nil, nil, errors.New("windows uninstall requires the node config path (derive the scheduled task name)")
	}
	if lockAcquire == nil {
		return nil, nil, errors.New("windows uninstall requires a node.lock acquire to prove the node exited")
	}
	if runner == nil {
		runner = execCommandRunner{}
	}
	owns, err := InspectWindowsInstall(runner, dataDir, configPath)
	if err != nil {
		return nil, nil, err
	}
	if owns.Exists {
		if _, err := runner.Run("schtasks", "/End", "/TN", owns.TaskName); err != nil {
			return nil, nil, fmt.Errorf("stop scheduled task: %w", err)
		}
	}
	if deadline <= 0 {
		deadline = joinStopDeadline
	}
	release, err := lockAcquire(dataDir, time.Now().Add(deadline))
	if err != nil {
		return nil, nil, fmt.Errorf("node-still-running: %w", err)
	}
	requery, err := VerifyWindowsTaskOwnership(runner, configPath)
	if err != nil {
		return nil, nil, errors.Join(err, release())
	}
	return requery, release, nil
}

// uninstallNodeServiceWindows 的停止证明分态：
//   - 派生任务在册 → 归属核验 → /End（/End 失败 fail loud）；
//   - 查询故障（非「不在册」）→ fail loud，任务与材料保留；
//   - 锁限时拿不到 → node-still-running fail loud（含同目录手工节点场景）；
//   - 拿到锁后重查系统归属：在册才 /Delete；副本无论是否存在都尝试删除。
//
// 删除顺序：持锁删派生任务与副本 → Cleanup（.leaving/config）→ release。
// 不删 node.lock。release 错误 errors.Join 上抛，不得 defer 丢掉。
func uninstallNodeServiceWindows(opts ServiceUninstallOptions, runner CommandRunner) error {
	owns, release, err := StopAndLockWindowsNode(runner, opts.ConfigPath, opts.DataDir, opts.LockAcquire, opts.StopDeadline)
	if err != nil {
		return err
	}
	finish := func(err error) error {
		return errors.Join(err, release())
	}
	xmlPath := filepath.Join(opts.DataDir, owns.TaskName+".task.xml")
	if owns.Exists {
		if _, err := runner.Run("schtasks", "/Delete", "/F", "/TN", owns.TaskName); err != nil {
			return finish(fmt.Errorf("delete scheduled task: %w", err))
		}
	}
	if err := os.Remove(xmlPath); err != nil && !os.IsNotExist(err) {
		return finish(err)
	}
	if opts.Cleanup != nil {
		if err := opts.Cleanup(); err != nil {
			return finish(err)
		}
	}
	return finish(nil)
}

func installedServiceDefinitionExists(path string) (bool, error) {
	_, err := os.Stat(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	return err == nil, err
}
