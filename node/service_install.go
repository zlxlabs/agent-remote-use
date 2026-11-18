package node

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
)

// 服务安装编排：join 写完 node.json 后调用 InstallNodeService，把「启动
// aru node run --config」装成常驻服务。定义内容相同不重写；仅 Restart=true
// 时重启现有服务。定义不同则替换并沿用各平台原有的重启路径。命令全经 CommandRunner
// 接口（测试注入 fake 断言 argv，不真装服务）；平台分派用可注入 Goos
// （默认 runtime.GOOS），darwin/windows 的 argv 序列因此可在 Linux CI 断言。

// CommandRunner 是执行外部命令的唯一出口：非零退出返回带合并输出的错误，
// 不重试。
type CommandRunner interface {
	Run(name string, args ...string) ([]byte, error)
}

type execCommandRunner struct{}

func (execCommandRunner) Run(name string, args ...string) ([]byte, error) {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("%s: %w\n%s", strings.Join(append([]string{name}, args...), " "),
			err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

// 服务安装状态。
const (
	ServiceInstalled = "installed" // 首次安装并启动
	ServiceReplaced  = "replaced"  // 定义内容变化，替换并重启
	ServiceUnchanged = "unchanged" // 定义相同，未写定义文件；是否重启取决于 Restart
)

// ServiceInstallResult 报告安装结果；Status 是三个 Service* 常量之一。
type ServiceInstallResult struct {
	DefinitionPath string
	Status         string
}

// ServiceInstallOptions：前三个字段必填（绝对路径）；其余为零值时用运行时
// 真实值，测试按需注入。
type ServiceInstallOptions struct {
	ArUPath    string
	ConfigPath string
	DataDir    string
	// User 是 windows 计划任务的登录触发账户（DOMAIN\user 形式）；空且
	// 目标平台是 windows 时在安装入口取当前账户，取不到报错不回退（#249）。
	// darwin/linux 流程不读。
	User string
	// Runner 是外部命令出口；nil 用 os/exec。
	Runner CommandRunner
	// Restart 表示配置文件已更新，定义不变时也必须重启运行中的服务以重读配置。
	Restart bool
	// Goos 平台分派；空用 runtime.GOOS。
	Goos string
	// HomeDir 是用户主目录（darwin plist 与 linux unit 路径的根）；空用
	// os.UserHomeDir。
	HomeDir string
	// UID 用于 darwin 的 gui/<uid> 域；0 用 os.Getuid。
	UID int
	// SessionKind 在 darwin 流程里探测当前会话；nil 用平台默认实现
	// （service_install_darwin.go 注入）。非 Aqua 会话返回带
	// service-install-requires-gui-session 的错误。
	SessionKind func(CommandRunner) error
}

// platformSessionKind 由各平台文件在 init 里赋值。
var platformSessionKind func(CommandRunner) error

// currentUser 返回当前账户（Windows 上是 DOMAIN\user 形式，os/user 文档
// 写明）。包级变量与 platformSessionKind 同款：Linux CI 上无法自然复现
// 「取不到」，注入失败锁 fail-loud 不回退（#249）。
var currentUser = func() (string, error) {
	u, err := user.Current()
	if err != nil {
		return "", err
	}
	return u.Username, nil
}

// InstallNodeService 按平台安装常驻服务；幂等语义见文件头注释。
func InstallNodeService(opts ServiceInstallOptions) (*ServiceInstallResult, error) {
	goos := opts.Goos
	if goos == "" {
		goos = runtime.GOOS
	}
	switch goos {
	case "darwin":
		return installNodeServiceDarwin(opts)
	case "windows":
		return installNodeServiceWindows(opts)
	default:
		return installNodeServiceSystemd(opts)
	}
}

func (opts ServiceInstallOptions) runner() CommandRunner {
	if opts.Runner != nil {
		return opts.Runner
	}
	return execCommandRunner{}
}

func (opts ServiceInstallOptions) homeDir() (string, error) {
	if opts.HomeDir != "" {
		return opts.HomeDir, nil
	}
	return os.UserHomeDir()
}

func (opts ServiceInstallOptions) spec() ServiceSpec {
	return ServiceSpec{ArUPath: opts.ArUPath, ConfigPath: opts.ConfigPath, DataDir: opts.DataDir, User: opts.User}
}

// validateDataDirHost 校验数据目录（安装流程真正建目录、写文件的宿主落点）
// 用宿主平台语义；定义内容里的目标平台路径校验在各生成器里。
func validateDataDirHost(dataDir string) error {
	if dataDir == "" {
		return fmt.Errorf("service install requires a non-empty data dir")
	}
	if !filepath.IsAbs(dataDir) {
		return fmt.Errorf("service install requires an absolute data dir, got %q", dataDir)
	}
	return nil
}

// serviceDefinitionState 比较已装定义与新生成内容：相同返回 (true, _, nil)；
// 不同或不存在返回 (false, existed, nil)；读盘的其他错误（如权限）上抛，
// 不静默当不存在。
func serviceDefinitionState(path string, def []byte) (unchanged, existed bool, err error) {
	existing, readErr := os.ReadFile(path)
	if readErr == nil {
		return bytes.Equal(existing, def), true, nil
	}
	if os.IsNotExist(readErr) {
		return false, false, nil
	}
	return false, false, readErr
}

type serviceDefinitionBackup struct {
	contents []byte
	mode     os.FileMode
	existed  bool
}

func snapshotServiceDefinition(path string, def []byte) (unchanged bool, backup serviceDefinitionBackup, err error) {
	contents, readErr := os.ReadFile(path)
	if os.IsNotExist(readErr) {
		return false, serviceDefinitionBackup{}, nil
	}
	if readErr != nil {
		return false, serviceDefinitionBackup{}, readErr
	}
	info, err := os.Stat(path)
	if err != nil {
		return false, serviceDefinitionBackup{}, err
	}
	backup = serviceDefinitionBackup{contents: contents, mode: info.Mode().Perm(), existed: true}
	return bytes.Equal(contents, def), backup, nil
}

func rollbackServiceDefinition(path string, backup serviceDefinitionBackup) error {
	if !backup.existed {
		err := os.Remove(path)
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if err := os.WriteFile(path, backup.contents, backup.mode); err != nil {
		return err
	}
	return os.Chmod(path, backup.mode)
}

func rollbackServiceDefinitionAfterFailure(path string, backup serviceDefinitionBackup, loadErr error) error {
	if rollbackErr := rollbackServiceDefinition(path, backup); rollbackErr != nil {
		return errors.Join(loadErr, fmt.Errorf("rollback service definition: %w", rollbackErr))
	}
	return loadErr
}

// mkdirNodeLogs 建数据目录下的日志目录（0700，与数据目录同权）；定义文件
// 与服务进程都只在目录存在后才写日志。
func mkdirNodeLogs(dataDir string) error {
	if err := os.MkdirAll(filepath.Join(dataDir, "logs"), 0o700); err != nil {
		return err
	}
	return nil
}

// installResult 统一三种平台流的结果构造：existed=true 是替换，否则首装。
func installResult(path string, existed bool) *ServiceInstallResult {
	status := ServiceInstalled
	if existed {
		status = ServiceReplaced
	}
	return &ServiceInstallResult{DefinitionPath: path, Status: status}
}

// installNodeServiceDarwin 装 LaunchAgent：~/Library/LaunchAgents/ 下写
// plist（0644），launchctl bootstrap gui/<uid> 拉起；替换时先 bootout 旧
// 实例再 bootstrap。Aqua 会话探测在写盘之前——SSH 会话下不产生任何副作用。
func installNodeServiceDarwin(opts ServiceInstallOptions) (*ServiceInstallResult, error) {
	if err := validateSpec("darwin", opts.spec()); err != nil {
		return nil, err
	}
	if err := validateDataDirHost(opts.DataDir); err != nil {
		return nil, err
	}
	home, err := opts.homeDir()
	if err != nil {
		return nil, err
	}
	runner := opts.runner()
	uid := opts.UID
	if uid == 0 {
		uid = os.Getuid()
	}
	plistPath := filepath.Join(home, "Library", "LaunchAgents", nodeServiceLabel+".plist")
	def, err := LaunchAgentPlist(opts.spec())
	if err != nil {
		return nil, err
	}
	unchanged, backup, err := snapshotServiceDefinition(plistPath, def)
	if err != nil {
		return nil, err
	}
	existed := backup.existed
	if unchanged {
		if opts.Restart {
			target := fmt.Sprintf("gui/%d/%s", uid, nodeServiceLabel)
			if _, err := runner.Run("launchctl", "kickstart", "-k", target); err != nil {
				return nil, fmt.Errorf("restart launchd service: %w", err)
			}
		}
		return &ServiceInstallResult{DefinitionPath: plistPath, Status: ServiceUnchanged}, nil
	}
	checkSession := opts.SessionKind
	if checkSession == nil {
		checkSession = platformSessionKind
	}
	if checkSession == nil {
		return nil, fmt.Errorf("darwin service install requires a session probe; pass SessionKind (test) or run on darwin")
	}
	if err := checkSession(runner); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(plistPath), 0o755); err != nil {
		return nil, err
	}
	if err := mkdirNodeLogs(opts.DataDir); err != nil {
		return nil, err
	}
	if err := os.WriteFile(plistPath, def, 0o644); err != nil {
		return nil, err
	}
	if existed {
		target := fmt.Sprintf("gui/%d/%s", uid, nodeServiceLabel)
		if _, err := runner.Run("launchctl", "bootout", target); err != nil {
			loadErr := fmt.Errorf("unload existing launchd service before replace: %w", err)
			return nil, rollbackServiceDefinitionAfterFailure(plistPath, backup, loadErr)
		}
	}
	if _, err := runner.Run("launchctl", "bootstrap", fmt.Sprintf("gui/%d", uid), plistPath); err != nil {
		loadErr := fmt.Errorf("bootstrap launchd service: %w", err)
		// bootout 成功后旧服务已卸载；不恢复旧 plist，否则下次 join 会再次
		// bootout 一个未加载的服务并永远无法到达 bootstrap。
		return nil, rollbackServiceDefinitionAfterFailure(plistPath, serviceDefinitionBackup{}, loadErr)
	}
	return installResult(plistPath, existed), nil
}

// installNodeServiceWindows 装当前用户登录计划任务：任务 XML 写进数据目录，
// 依次 schtasks /Create /F（建或覆盖定义）→ /End → /Run。End 无条件执行，
// 不看定义文件是否存在：existed 只说明数据目录下有没有任务 XML，说明不了
// 系统里有没有同名任务在跑——手工脚本 install-node.ps1 注册的同名任务就不
// 写这个 XML，此时 IgnoreNew 会让 /Run 被忽略、旧动作一直跑旧代码。真机
// 实测（#81）：End 会连同 cmd /c 的子进程一起结束，不留孤儿双实例；对
// 「未运行」的任务返回 0，所以首装也无副作用。任何一步失败直接上抛，不重试。
func installNodeServiceWindows(opts ServiceInstallOptions) (*ServiceInstallResult, error) {
	if opts.User == "" {
		account, err := currentUser()
		if err != nil {
			return nil, fmt.Errorf("windows service install requires the current account: %w", err)
		}
		opts.User = account
	}
	if err := validateSpec("windows", opts.spec()); err != nil {
		return nil, err
	}
	if err := validateDataDirHost(opts.DataDir); err != nil {
		return nil, err
	}
	xmlPath := filepath.Join(opts.DataDir, nodeServiceName+".task.xml")
	def, err := WindowsTaskXML(opts.spec())
	if err != nil {
		return nil, err
	}
	unchanged, existed, err := serviceDefinitionState(xmlPath, def)
	if err != nil {
		return nil, err
	}
	if unchanged {
		if opts.Restart {
			runner := opts.runner()
			if _, err := runner.Run("schtasks", "/End", "/TN", nodeServiceName); err != nil {
				return nil, fmt.Errorf("stop existing scheduled task before restart: %w", err)
			}
			if _, err := runner.Run("schtasks", "/Run", "/TN", nodeServiceName); err != nil {
				return nil, fmt.Errorf("restart scheduled task: %w", err)
			}
		}
		return &ServiceInstallResult{DefinitionPath: xmlPath, Status: ServiceUnchanged}, nil
	}
	if err := mkdirNodeLogs(opts.DataDir); err != nil {
		return nil, err
	}
	temp, err := os.CreateTemp(opts.DataDir, nodeServiceName+".task-*.xml")
	if err != nil {
		return nil, err
	}
	tempPath := temp.Name()
	if _, err := temp.Write(def); err != nil {
		closeErr := temp.Close()
		removeErr := os.Remove(tempPath)
		if closeErr != nil || removeErr != nil {
			return nil, fmt.Errorf("write temporary task definition: %w (close: %v, remove: %v)", err, closeErr, removeErr)
		}
		return nil, err
	}
	if err := temp.Close(); err != nil {
		if removeErr := os.Remove(tempPath); removeErr != nil {
			return nil, fmt.Errorf("close temporary task definition: %w (remove: %v)", err, removeErr)
		}
		return nil, err
	}
	runner := opts.runner()
	if _, err := runner.Run("schtasks", "/Create", "/F", "/TN", nodeServiceName, "/XML", tempPath); err != nil {
		if removeErr := os.Remove(tempPath); removeErr != nil {
			return nil, fmt.Errorf("create scheduled task: %w (remove temporary task definition: %v)", err, removeErr)
		}
		return nil, fmt.Errorf("create scheduled task: %w", err)
	}
	if err := os.Rename(tempPath, xmlPath); err != nil {
		if removeErr := os.Remove(tempPath); removeErr != nil {
			return nil, fmt.Errorf("commit scheduled task definition: %w (remove temporary task definition: %v)", err, removeErr)
		}
		return nil, fmt.Errorf("commit scheduled task definition: %w", err)
	}
	// End 无条件执行：existed 只看数据目录的 XML 文件，说明不了系统里有没有
	// 同名任务在跑（手工脚本装过同名任务且不写这个 XML）；IgnoreNew 下不
	// End，/Run 会被忽略，旧动作继续跑旧代码。End 对未运行任务返回 0。
	if _, err := runner.Run("schtasks", "/End", "/TN", nodeServiceName); err != nil {
		return nil, fmt.Errorf("stop existing scheduled task before start: %w", err)
	}
	if _, err := runner.Run("schtasks", "/Run", "/TN", nodeServiceName); err != nil {
		return nil, fmt.Errorf("start scheduled task: %w", err)
	}
	return installResult(xmlPath, existed), nil
}

// installNodeServiceSystemd 装 systemd user unit：~/.config/systemd/user/ 下
// 写 unit（0644），daemon-reload 后 enable --now（首次）或 restart（替换；
// enable 状态在替换时保持，无需重跑）。
func installNodeServiceSystemd(opts ServiceInstallOptions) (*ServiceInstallResult, error) {
	if err := validateSpec("linux", opts.spec()); err != nil {
		return nil, err
	}
	if err := validateDataDirHost(opts.DataDir); err != nil {
		return nil, err
	}
	home, err := opts.homeDir()
	if err != nil {
		return nil, err
	}
	unitPath := filepath.Join(home, ".config", "systemd", "user", nodeServiceName+".service")
	def, err := SystemdUnit(opts.spec())
	if err != nil {
		return nil, err
	}
	unchanged, backup, err := snapshotServiceDefinition(unitPath, def)
	if err != nil {
		return nil, err
	}
	existed := backup.existed
	if unchanged {
		if opts.Restart {
			if _, err := opts.runner().Run("systemctl", "--user", "restart", nodeServiceName+".service"); err != nil {
				return nil, fmt.Errorf("restart systemd user service: %w", err)
			}
		}
		return &ServiceInstallResult{DefinitionPath: unitPath, Status: ServiceUnchanged}, nil
	}
	if err := os.MkdirAll(filepath.Dir(unitPath), 0o755); err != nil {
		return nil, err
	}
	if err := mkdirNodeLogs(opts.DataDir); err != nil {
		return nil, err
	}
	if err := os.WriteFile(unitPath, def, 0o644); err != nil {
		return nil, err
	}
	runner := opts.runner()
	if _, err := runner.Run("systemctl", "--user", "daemon-reload"); err != nil {
		loadErr := fmt.Errorf("systemctl --user failed (no systemd user session?): %w", err)
		return nil, rollbackServiceDefinitionAfterFailure(unitPath, backup, loadErr)
	}
	unit := nodeServiceName + ".service"
	if existed {
		if _, err := runner.Run("systemctl", "--user", "restart", unit); err != nil {
			loadErr := fmt.Errorf("restart systemd user service: %w", err)
			return nil, rollbackServiceDefinitionAfterFailure(unitPath, backup, loadErr)
		}
	} else {
		if _, err := runner.Run("systemctl", "--user", "enable", "--now", unit); err != nil {
			loadErr := fmt.Errorf("enable systemd user service: %w", err)
			return nil, rollbackServiceDefinitionAfterFailure(unitPath, backup, loadErr)
		}
	}
	return installResult(unitPath, existed), nil
}
