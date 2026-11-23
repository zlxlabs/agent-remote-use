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
	"time"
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
	// SystemDir 是 windows 任务动作 conhost 的系统目录绝对路径来源（拼
	// WindowsConhostPath，与节点父身份校验同源）；空用缺省 C:\Windows\System32。
	// darwin/linux 流程不读。
	SystemDir string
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
	return ServiceSpec{ArUPath: opts.ArUPath, ConfigPath: opts.ConfigPath, DataDir: opts.DataDir, User: opts.User, SystemDir: opts.SystemDir}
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

// windowsInstallDataDir 切出规范安装 config 的父目录。按 Windows 语义用反斜
// 杠切分：规范身份可能是 windows 形状串，而 filepath.Dir 在非 Windows 测试
// 宿主上不认反斜杠；POSIX 形状（非 Windows 生产、Linux 测试）走 filepath.Dir。
func windowsInstallDataDir(configPath string) string {
	if i := strings.LastIndexByte(configPath, '\\'); i >= 0 {
		if i == 2 && len(configPath) > 2 && configPath[1] == ':' {
			return configPath[:3]
		}
		return configPath[:i]
	}
	return filepath.Dir(configPath)
}

// windows 停旧截止：/End 后父退出经节点任务模式传导，锁等待给足余量；
// 测试经注入的 waitLock 直接控制结果，不依赖真实时长。
const joinStopDeadline = 30 * time.Second

// windowsTaskQueryMissing 只把两个有真实 absent 证据的 HRESULT 归为缺席；
// runner 错误经 %w 包装后由 errors.As 取真实退出码，绝不检查错误文案或 argv。
func windowsTaskQueryMissing(taskName string, err error) (bool, error) {
	if err == nil {
		return false, nil
	}
	var exitCoder interface{ ExitCode() int }
	if errors.As(err, &exitCoder) {
		switch uint32(exitCoder.ExitCode()) {
		case 0x80070002, 0x80070003:
			return true, nil
		}
	}
	return false, fmt.Errorf("task-query-failed: query scheduled task %s: %w", taskName, err)
}

// queryWindowsTaskDefinition 读系统侧任务 XML：rc0 且 XML 有效才算在册；
// 精确 absent 返回 (nil, nil)，其他查询/编码/XML 错误 fail loud。
func queryWindowsTaskDefinition(runner CommandRunner, taskName string) ([]byte, error) {
	out, err := runner.Run("schtasks", "/Query", "/TN", taskName, "/XML", "/HRESULT")
	missing, qerr := windowsTaskQueryMissing(taskName, err)
	if qerr != nil {
		return nil, qerr
	}
	if missing {
		return nil, nil
	}
	if err := validateWindowsTaskXML(out); err != nil {
		return nil, fmt.Errorf("task-query-failed: scheduled task %s returned invalid XML: %w", taskName, err)
	}
	return out, nil
}

// LegacyWindowsNodeTaskPresent 报告旧版固定任务名是否在册（旧安装的 join
// 用固定名 aru-node 注册，动作经 cmd /c 重定向，退出无法证明——#303 根因）。
// 查询故障上抛不当不在册，调用方必须在副作用前先问它（PR1 只 fail loud）。
func LegacyWindowsNodeTaskPresent(runner CommandRunner) (bool, error) {
	if runner == nil {
		runner = execCommandRunner{}
	}
	definition, err := queryWindowsTaskDefinition(runner, nodeServiceName)
	if err != nil {
		return false, err
	}
	return definition != nil, nil
}

// ErrLegacyWindowsNode 是 PR1 遇到旧版安装时的 fail-loud 哨兵错误：
// 各入口（join/leave/install/uninstall/locator）用 errors.Is 判别并拒绝
// 产生任何副作用（PR1 不迁移，PR2 开放安全迁移）。
var ErrLegacyWindowsNode = errors.New("legacy-node-install-detected: scheduled task " + nodeServiceName +
	" was installed by an older aru and its node cannot be stopped or proven exited by this build" +
	"; remove that install manually (schtasks /End + /Delete, then remove its data dir), then re-run")

// WindowsTaskOwnership 是派生任务的在册状态与归属核验结论。
type WindowsTaskOwnership struct {
	// TaskName 是本次身份核验实际查询的派生任务名，供安装、卸载、join 与 doctor 复用。
	TaskName string
	// Exists 表示派生任务在系统侧在册。
	Exists bool
	// Definition 是在册时的任务 XML 原始字节（schtasks /Query /XML /HRESULT 输出）。
	Definition []byte
}

// VerifyWindowsTaskOwnership 查询 configPath 派生任务并核对动作 --config
// 归属：不在册返回 Exists=false；在册且归属本安装返回 Exists=true；在册但
// 定义坏或指向其他安装时返回错误——调用方不得对带错误的结果产生副作用
// （不 /F 覆盖、不 /End、不 /Delete）。仅两个有真实证据的 absent HRESULT
// 返回 Exists=false，其他查询故障 fail loud；退出证明仍由锁负责。
func VerifyWindowsTaskOwnership(runner CommandRunner, configPath string) (*WindowsTaskOwnership, error) {
	if runner == nil {
		runner = execCommandRunner{}
	}
	canon, err := ResolveWindowsInstallIdentity(configPath)
	if err != nil {
		return nil, err
	}
	taskName, err := WindowsNodeTaskName(canon)
	if err != nil {
		return nil, err
	}
	def, err := queryWindowsTaskDefinition(runner, taskName)
	if err != nil {
		return nil, err
	}
	if def == nil {
		return &WindowsTaskOwnership{TaskName: taskName}, nil
	}
	got, err := parseWindowsTaskConfigPath(def)
	if err != nil {
		return nil, fmt.Errorf("scheduled task %s has an unreadable definition: %w", taskName, err)
	}
	if _, err := RequireWindowsIdentityFixedPoint(got); err != nil {
		return nil, fmt.Errorf("scheduled task %s: %w", taskName, err)
	}
	gotName, err := WindowsNodeTaskName(got)
	if err != nil {
		return nil, fmt.Errorf("scheduled task %s has an invalid config path %q: %w", taskName, got, err)
	}
	if gotName != taskName {
		return nil, fmt.Errorf("scheduled task %s points at another install (config %q, want %q); refusing to touch it", taskName, got, configPath)
	}
	return &WindowsTaskOwnership{TaskName: taskName, Exists: true, Definition: def}, nil
}

// CheckWindowsTaskDefinitionAliases 在任务/本地文件副作用前拒绝数据目录中其他派生任务名的
// 本地 XML 副本；副本可能是旧路径拼写或部分安装的残留，错误同时给出文件与其
// XML 记录的 config 路径，不写入新的身份状态。
func CheckWindowsTaskDefinitionAliases(dataDir, configPath string) error {
	if dataDir == "" || !filepath.IsAbs(dataDir) {
		return fmt.Errorf("windows task alias check requires an absolute data directory, got %q", dataDir)
	}
	canon, err := ResolveWindowsInstallIdentity(configPath)
	if err != nil {
		return err
	}
	taskName, err := WindowsNodeTaskName(canon)
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		return fmt.Errorf("read Windows node data directory %s: %w", dataDir, err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, "aru-node-") || !strings.HasSuffix(name, ".task.xml") ||
			name == taskName+".task.xml" {
			continue
		}
		path := filepath.Join(dataDir, name)
		definition, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read aliased scheduled task definition %s: %w", path, err)
		}
		recordedConfig, parseErr := parseWindowsTaskConfigPath(definition)
		if parseErr != nil {
			return fmt.Errorf("aliased scheduled task definition %s has an unreadable recorded config path: %w", path, parseErr)
		}
		return fmt.Errorf("aliased scheduled task definition %s records config %s; refusing to touch it", path, recordedConfig)
	}
	return nil
}

// InspectWindowsInstall 是 Windows leave/uninstall/join 共用的只读核验：旧固定名、
// 别名副本、派生任务归属。不读 .leaving（leave 当中断重跑凭据，join 在调用方
// 拒绝残留封存）。查询故障与他安装归属 fail loud，无副作用。
func InspectWindowsInstall(runner CommandRunner, dataDir, configPath string) (*WindowsTaskOwnership, error) {
	if runner == nil {
		runner = execCommandRunner{}
	}
	legacy, err := LegacyWindowsNodeTaskPresent(runner)
	if err != nil {
		return nil, err
	}
	if legacy {
		return nil, ErrLegacyWindowsNode
	}
	if err := CheckWindowsTaskDefinitionAliases(dataDir, configPath); err != nil {
		return nil, err
	}
	return VerifyWindowsTaskOwnership(runner, configPath)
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

// windowsPublishState 报告一次 Windows 定义发布在系统侧与启动语义上的事实，
// 供调用方决定要不要 /Run 以及如何在 /Create 已生效但 sidecar 失败时补偿。
type windowsPublishState struct {
	// TaskName 是本次发布核验的派生任务名（/End、/Run 的目标）。
	TaskName string
	// Created 表示 /Create 已在系统侧生效；sidecar 提交失败时它仍为 true。
	Created bool
	// Launch 表示按本次调用语义需要启动：首装/替换恒为 true，unchanged 时
	// 取 Restart。
	Launch bool
}

// windowsEndTask 结束在册的 Windows 计划任务；runner 为 nil 用 os/exec。
// 消费者：StopAndLockWindowsNode（leave/卸载/join 共用）与 join 的二次 /End。
func windowsEndTask(runner CommandRunner, taskName string) ([]byte, error) {
	if runner == nil {
		runner = execCommandRunner{}
	}
	out, err := runner.Run("schtasks", "/End", "/TN", taskName)
	if err != nil {
		return out, fmt.Errorf("stop scheduled task %s: %w", taskName, err)
	}
	return out, nil
}

// runWindowsNodeTask 显式启动已发布的 Windows 计划任务。发布与启动分离是
// join 换代的核心约束：定义必须在写新凭据之前发布，锁释放之后才启动。
func runWindowsNodeTask(runner CommandRunner, taskName string) error {
	if runner == nil {
		runner = execCommandRunner{}
	}
	if _, err := runner.Run("schtasks", "/Run", "/TN", taskName); err != nil {
		return fmt.Errorf("start scheduled task %s: %w", taskName, err)
	}
	return nil
}

// installNodeServiceWindows 装当前用户登录计划任务并启动（任务名按 config
// 路径派生，#303）：发布定义后显式 /Run。调用方保证旧节点已停（不持节点锁）；
// 本函数不 /End——停旧与退出证明是 join 的前置责任。
func installNodeServiceWindows(opts ServiceInstallOptions) (*ServiceInstallResult, error) {
	// 公开安装入口自行查询归属：它没有 join 的字节 0 窗口，也没有锁内快照。
	res, state, err := publishWindowsNodeTask(opts, true, nil)
	if err != nil {
		return nil, err
	}
	if state.Launch {
		if err := runWindowsNodeTask(opts.runner(), state.TaskName); err != nil {
			return nil, err
		}
	}
	return res, nil
}

// publishWindowsNodeTask 发布 Windows 任务定义，从不 /Run：固定名旧任务在册 →
// legacy fail loud（不覆盖不停他安装）；归属核验通过后才写定义——派生任务
// 不在册用 /Create（无 /F：首装不得覆盖任何同名任务，竞态由 schtasks 自身
// 报错兑住）；在册且归属本安装才 /F 覆盖自己的任务。
//
// allowUnchanged 决定定义与系统动作语义一致时能否走 unchanged 快速路径：
// 公开 InstallNodeService 的重启语义需要它；join 换代传 false，必须显式
// /Create（否则旧动作的注册可能被当成「定义没变」而跳过覆盖）。
//
// locked 是调用方在字节 0 内已经取到的归属结论（join 传 StopAndLock 的
// requery，公开安装传 nil）。非 nil 时本函数不再查询旧固定名/别名/归属：
// 覆盖决定（/F）与调用方的二次 /End 必须基于同一个在册结果（R4-2）。快照与
// config 派生身份不一致、或在册却没有定义字节时 fail loud。
func publishWindowsNodeTask(opts ServiceInstallOptions, allowUnchanged bool, locked *WindowsTaskOwnership) (*ServiceInstallResult, windowsPublishState, error) {
	var state windowsPublishState
	canonArU, err := ResolveWindowsInstallIdentity(opts.ArUPath)
	if err != nil {
		return nil, state, err
	}
	canonCfg, err := ResolveWindowsInstallIdentity(opts.ConfigPath)
	if err != nil {
		return nil, state, err
	}
	opts.ArUPath, opts.ConfigPath = canonArU, canonCfg
	if opts.User == "" {
		account, err := currentUser()
		if err != nil {
			return nil, state, fmt.Errorf("windows service install requires the current account: %w", err)
		}
		opts.User = account
	}
	if err := validateSpec("windows", opts.spec()); err != nil {
		return nil, state, err
	}
	if err := validateDataDirHost(opts.DataDir); err != nil {
		return nil, state, err
	}
	runner := opts.runner()
	var owns *WindowsTaskOwnership
	if locked != nil {
		derived, err := WindowsNodeTaskName(opts.ConfigPath)
		if err != nil {
			return nil, state, err
		}
		if locked.TaskName != "" && locked.TaskName != derived {
			return nil, state, fmt.Errorf("scheduled task snapshot mismatch: locked ownership is %q but config %s derives %q",
				locked.TaskName, opts.ConfigPath, derived)
		}
		if locked.Exists && len(locked.Definition) == 0 {
			return nil, state, fmt.Errorf("scheduled task snapshot for %s reports an installed task without a definition", derived)
		}
		owns = &WindowsTaskOwnership{TaskName: derived, Exists: locked.Exists, Definition: locked.Definition}
	} else {
		legacy, err := LegacyWindowsNodeTaskPresent(runner)
		if err != nil {
			return nil, state, err
		}
		if legacy {
			return nil, state, ErrLegacyWindowsNode
		}
		if err := CheckWindowsTaskDefinitionAliases(opts.DataDir, opts.ConfigPath); err != nil {
			return nil, state, err
		}
		verified, err := VerifyWindowsTaskOwnership(runner, opts.ConfigPath)
		if err != nil {
			return nil, state, err
		}
		owns = verified
	}
	taskName := owns.TaskName
	state.TaskName = taskName
	xmlPath := filepath.Join(opts.DataDir, taskName+".task.xml")
	def, err := WindowsTaskXML(opts.spec())
	if err != nil {
		return nil, state, err
	}
	if allowUnchanged {
		unchanged, _, err := serviceDefinitionState(xmlPath, def)
		if err != nil {
			return nil, state, err
		}
		if unchanged && owns.Exists {
			actual, err := parseWindowsTaskAction(owns.Definition)
			if err != nil {
				return nil, state, fmt.Errorf("read registered scheduled task action: %w", err)
			}
			expected, err := parseWindowsTaskAction(def)
			if err != nil {
				return nil, state, fmt.Errorf("read desired scheduled task action: %w", err)
			}
			equivalent, err := windowsTaskActionEquivalent(actual, expected)
			if err != nil {
				return nil, state, fmt.Errorf("compare scheduled task launch semantics: %w", err)
			}
			triggersSame, err := windowsTaskTriggersEquivalent(owns.Definition, def)
			if err != nil {
				return nil, state, fmt.Errorf("compare scheduled task triggers: %w", err)
			}
			// 任务被禁用或缺 Settings/Enabled 时启动语义已变，必须 /Create /F
			// 收敛（R4-3）；缺 Triggers 在 triggersSame 里已经算「不同」。
			enabledSame, err := windowsTaskEnabledEquivalent(owns.Definition, def)
			if err != nil {
				return nil, state, fmt.Errorf("compare scheduled task enablement: %w", err)
			}
			if equivalent && triggersSame && enabledSame {
				state.Launch = opts.Restart
				return &ServiceInstallResult{DefinitionPath: xmlPath, Status: ServiceUnchanged}, state, nil
			}
		}
	}
	existed := owns.Exists
	if err := mkdirNodeLogs(opts.DataDir); err != nil {
		return nil, state, err
	}
	temp, err := os.CreateTemp(opts.DataDir, taskName+".task-*.xml")
	if err != nil {
		return nil, state, err
	}
	tempPath := temp.Name()
	if _, err := temp.Write(def); err != nil {
		closeErr := temp.Close()
		removeErr := os.Remove(tempPath)
		if closeErr != nil || removeErr != nil {
			return nil, state, fmt.Errorf("write temporary task definition: %w (close: %v, remove: %v)", err, closeErr, removeErr)
		}
		return nil, state, err
	}
	if err := temp.Close(); err != nil {
		if removeErr := os.Remove(tempPath); removeErr != nil {
			return nil, state, fmt.Errorf("close temporary task definition: %w (remove: %v)", err, removeErr)
		}
		return nil, state, err
	}
	createArgs := []string{"/Create"}
	if owns.Exists {
		// 归属核验已通过：只覆盖自己的派生任务。
		createArgs = append(createArgs, "/F")
	}
	createArgs = append(createArgs, "/TN", taskName, "/XML", tempPath)
	if _, err := runner.Run("schtasks", createArgs...); err != nil {
		if removeErr := os.Remove(tempPath); removeErr != nil {
			return nil, state, fmt.Errorf("create scheduled task: %w (remove temporary task definition: %v)", err, removeErr)
		}
		return nil, state, fmt.Errorf("create scheduled task: %w", err)
	}
	// /Create 已生效：即使后续 sidecar 提交失败，调用方（join）仍要按它补偿。
	state.Created = true
	if err := os.Rename(tempPath, xmlPath); err != nil {
		if removeErr := os.Remove(tempPath); removeErr != nil {
			return nil, state, fmt.Errorf("commit scheduled task definition: %w (remove temporary task definition: %v)", err, removeErr)
		}
		return nil, state, fmt.Errorf("commit scheduled task definition: %w", err)
	}
	state.Launch = true
	return installResult(xmlPath, existed), state, nil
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
