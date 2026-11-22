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
// 归属核验通过才 /End；限时取得 node.lock（LockAcquire 注入，真实实现持锁
// 返回 release）才允许删除——锁是唯一阳性退出证明，查询结论只决定是否发
// /End，不当阴性证据（#303 设计文档线性格论证）。darwin/linux 沿用原路径，
// 行为不变。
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

// uninstallNodeServiceWindows 的停止证明分态：
//   - 派生任务在册 → 归属核验 → /End（/End 失败 fail loud）；
//   - 查询故障（非「不在册」）→ fail loud，任务与材料保留；
//   - 锁限时拿不到 → node-still-running fail loud（含同目录手工节点场景）；
//   - 拿到锁后：数据目录副本存在才发 /Delete（副本是本仓的写入产物，无
//     本地化判别问题；副本缺失即任务从未装过）；/Delete 失败 fail loud。
//
// 删除顺序：持锁删派生任务与副本 → release → 调用方删令牌封存/config/锁文件。
func uninstallNodeServiceWindows(opts ServiceUninstallOptions, runner CommandRunner) error {
	if opts.ConfigPath == "" {
		return errors.New("windows uninstall requires the node config path (derive the scheduled task name)")
	}
	if opts.LockAcquire == nil {
		return errors.New("windows uninstall requires a node.lock acquire to prove the node exited")
	}
	legacy, err := LegacyWindowsNodeTaskPresent(runner)
	if err != nil {
		return err
	}
	if legacy {
		return ErrLegacyWindowsNode
	}
	taskName, err := WindowsNodeTaskName(opts.ConfigPath)
	if err != nil {
		return err
	}
	if err := CheckWindowsTaskDefinitionAliases(opts.DataDir, opts.ConfigPath); err != nil {
		return err
	}
	xmlPath := filepath.Join(opts.DataDir, taskName+".task.xml")
	owns, err := VerifyWindowsTaskOwnership(runner, opts.ConfigPath)
	if err != nil {
		return err
	}
	if owns.Exists {
		if _, err := runner.Run("schtasks", "/End", "/TN", taskName); err != nil {
			return fmt.Errorf("stop scheduled task: %w", err)
		}
	}
	deadline := opts.StopDeadline
	if deadline <= 0 {
		deadline = joinStopDeadline
	}
	release, err := opts.LockAcquire(opts.DataDir, time.Now().Add(deadline))
	if err != nil {
		return fmt.Errorf("node-still-running: %w", err)
	}
	defer func() { _ = release() }()
	exists, err := installedServiceDefinitionExists(xmlPath)
	if err != nil {
		return err
	}
	if exists {
		if _, err := runner.Run("schtasks", "/Delete", "/F", "/TN", taskName); err != nil {
			return fmt.Errorf("delete scheduled task: %w", err)
		}
		if err := os.Remove(xmlPath); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func installedServiceDefinitionExists(path string) (bool, error) {
	_, err := os.Stat(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	return err == nil, err
}
