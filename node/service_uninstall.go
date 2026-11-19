package node

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

// ServiceUninstallOptions 收拢卸载服务所需的平台与命令出口；测试注入命令
// 执行器，断言实际 argv，不在测试机停止真实服务。
type ServiceUninstallOptions struct {
	Goos    string
	HomeDir string
	DataDir string
	Runner  CommandRunner
	UID     int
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
		path := filepath.Join(opts.DataDir, nodeServiceName+".task.xml")
		exists, err := installedServiceDefinitionExists(path)
		if err != nil || !exists {
			return err
		}
		if _, err := runner.Run("schtasks", "/End", "/TN", nodeServiceName); err != nil {
			return fmt.Errorf("stop scheduled task: %w", err)
		}
		if _, err := runner.Run("schtasks", "/Delete", "/F", "/TN", nodeServiceName); err != nil {
			return fmt.Errorf("delete scheduled task: %w", err)
		}
		return os.Remove(path)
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

func installedServiceDefinitionExists(path string) (bool, error) {
	_, err := os.Stat(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	return err == nil, err
}
