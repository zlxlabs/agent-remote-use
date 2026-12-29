package hostsvc

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// CommandRunner runs a host command once and returns its combined output.
type CommandRunner interface {
	Run(name string, args ...string) ([]byte, error)
}

// ExecCommandRunner invokes the system service manager without a shell.
type ExecCommandRunner struct{}

func (ExecCommandRunner) Run(name string, args ...string) ([]byte, error) {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil {
		return out, fmt.Errorf("%s: %w\n%s", strings.Join(append([]string{name}, args...), " "), err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

// NodeServices ties Windows identity and account lookup to one lifecycle.
// The zero value uses the host; tests use the same dependencies for preflight,
// locked ownership checks, and publication.
type NodeServices struct {
	ResolveWindowsPath func(string) (string, error)
	WindowsAccount     func() (string, error)
}

const (
	NodeServiceLabel    = "com.zlxlabs.aru-node"
	NodeServiceName     = "aru-node" // systemd basename and the legacy fixed Windows task name.
	NodeSystemdUnitName = NodeServiceName + ".service"
)

// ServiceSpec 是服务定义的全部输入。三个路径都必须是绝对路径：服务由
// launchd / 计划任务 / systemd 在别的 cwd 下拉起，相对路径不可解析。
type ServiceSpec struct {
	ArUPath    string
	ConfigPath string
	DataDir    string
	// User 是登录触发器绑定的 Windows 账户（DOMAIN\user 形式）：不带
	// UserId 的 LogonTrigger 是「任何用户登录」触发器，只允许管理员创建
	// （#249）。只有 WindowsTaskXML 读它，darwin/linux 生成器不读。
	User string
	// SystemDir 是 Windows 系统目录（System32）绝对路径，任务动作的 conhost
	// 用它拼绝对命令路径——与节点父身份校验比较的系统目录 conhost 同源
	// （cmd/aru/node_task_windows.go），生产与校验不会各指一个文件。空值用
	// 缺省 C:\Windows\System32（join 安装链在 Windows 上经 GetSystemDirectory
	// 填充真实值，#303 独立审查 F4——不再从 %SystemRoot% 拼接，环境变量与
	// 真实系统目录可能不一致）。只有 WindowsTaskXML 读它。
	SystemDir string
}

// NodeLogPaths 返回节点 stdout / stderr 日志路径，位于数据目录的 logs/ 下，
// 分隔符按目标平台（生成器是纯函数，构建平台 ≠ 目标平台）。首版不轮转：
// launchd 与 systemd 都是 append 语义，文件会随节点日志增长；节点日志每行
// 带 call_id/lease_id/device 且不含工具参数，量级可控，轮转留给后续卡。
// 消费者：darwin plist 与 linux unit 生成器把路径写进定义；Windows 计划任务
// 动作不再经 cmd /c 重定向（#303），改由节点自身在任务模式下打开同一函数
// 给出的路径追加写（cmd/aru/node_task_windows.go）。
func NodeLogPaths(goos, dataDir string) (outLog, errLog string) {
	base := strings.TrimRight(dataDir, `/\`)
	if goos == "windows" {
		return base + `\logs\node.out.log`, base + `\logs\node.err.log`
	}
	return base + "/logs/node.out.log", base + "/logs/node.err.log"
}

// validateSpec 校验定义内容里的路径（ArUPath/ConfigPath）非空且符合目标
// 平台语义的绝对路径；windows 另要求 User 非空——缺 UserId 的 LogonTrigger
// 是「任何用户登录」触发器（#249），宁可拒绝也不生成。DataDir 的落点由
// 安装流程用宿主语义另行校验。
func validateSpec(goos string, spec ServiceSpec) error {
	fields := []struct{ name, value string }{
		{"aru path", spec.ArUPath},
		{"config path", spec.ConfigPath},
		{"data dir", spec.DataDir},
	}
	for _, f := range fields {
		if f.value == "" {
			return fmt.Errorf("service definition requires a non-empty %s", f.name)
		}
	}
	if goos == "windows" && spec.User == "" {
		return fmt.Errorf("service definition requires a non-empty windows logon user")
	}
	for _, f := range []struct{ name, value string }{
		{"aru path", spec.ArUPath},
		{"config path", spec.ConfigPath},
	} {
		if !pathIsAbs(goos, f.value) {
			return fmt.Errorf("service definition requires an absolute %s, got %q", f.name, f.value)
		}
	}
	return nil
}

// pathIsAbs 判定目标平台语义下的绝对路径：darwin/linux 是 Unix 路径；
// windows 是盘符（X:\）或 UNC（\\）开头。生成器在任意构建平台都能校验
// 三平台定义，这是 Linux CI 字节级测试的前提。
func pathIsAbs(goos, p string) bool {
	if goos == "windows" {
		if strings.HasPrefix(p, `\\`) {
			return true // UNC
		}
		if len(p) >= 3 && p[1] == ':' && (p[2] == '\\' || p[2] == '/') {
			return true
		}
		return false
	}
	return filepath.IsAbs(p)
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
	// （launchd.go）。非 Aqua 会话返回带
	// service-install-requires-gui-session 的错误。
	SessionKind func(CommandRunner) error
}

const GatewayServiceLabel = "com.zlxlabs.aru-gateway"

func LaunchAgentPath(home, label string) string {
	return filepath.Join(home, "Library", "LaunchAgents", label+".plist")
}

func NodeLaunchAgentPlist(aruPath, configPath, outLog, errLog string) []byte {
	return launchAgentPlist(NodeServiceLabel, []string{aruPath, "node", "run", "--config", configPath}, outLog, errLog, true)
}

var legacyPlistEscape = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

func launchAgentPlist(label string, args []string, outLog, errLog string, legacyNode bool) []byte {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
`)
	writeValue := func(indent, value string) {
		b.WriteString(indent + "<string>")
		if legacyNode {
			// Existing node definitions use literal quotes in element text.
			b.WriteString(legacyPlistEscape.Replace(value))
		} else {
			_ = xml.EscapeText(&b, []byte(value)) // strings.Builder.Write never fails.
		}
		b.WriteString("</string>\n")
	}
	b.WriteString("\t<key>Label</key>\n")
	writeValue("\t", label)
	b.WriteString("\t<key>ProgramArguments</key>\n\t<array>\n")
	for _, arg := range args {
		writeValue("\t\t", arg)
	}
	b.WriteString("\t</array>\n\t<key>RunAtLoad</key>\n\t<true/>\n\t<key>KeepAlive</key>\n\t<true/>\n")
	b.WriteString("\t<key>StandardOutPath</key>\n")
	writeValue("\t", outLog)
	b.WriteString("\t<key>StandardErrorPath</key>\n")
	writeValue("\t", errLog)
	b.WriteString("</dict>\n</plist>\n")
	return []byte(b.String())
}

func InstallGatewayLaunchAgent(home string, uid int, dataDir string, args []string, runner CommandRunner) error {
	definitionPath := LaunchAgentPath(home, GatewayServiceLabel)
	logPath := filepath.Join(dataDir, "logs", "gateway.log")
	definition := launchAgentPlist(GatewayServiceLabel, args, logPath, logPath, false)
	if err := writeGatewayDefinition(definitionPath, logPath, definition); err != nil {
		return err
	}
	domain := fmt.Sprintf("gui/%d", uid)
	out, err := runner.Run("launchctl", "list")
	if err != nil {
		return fmt.Errorf("list launchd services: %w", err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 && fields[len(fields)-1] == GatewayServiceLabel {
			if _, err := runner.Run("launchctl", "bootout", domain+"/"+GatewayServiceLabel); err != nil {
				return fmt.Errorf("bootout existing gateway service: %w", err)
			}
			break
		}
	}
	if _, err := runner.Run("launchctl", "bootstrap", domain, definitionPath); err != nil {
		return fmt.Errorf("bootstrap gateway service: %w", err)
	}
	return nil
}

func (opts ServiceInstallOptions) runner() CommandRunner {
	if opts.Runner != nil {
		return opts.Runner
	}
	return ExecCommandRunner{}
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
	// 传入 .leaving 与 config 删除，使文件清理由 cmd/aru 持有却落在宿主管理器
	// 的锁窗口内；darwin/linux 不读。
	Cleanup func() error
}

func installedServiceDefinitionExists(path string) (bool, error) {
	_, err := os.Stat(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	return err == nil, err
}

// ErrNodeServiceNotFound 表示本机没有已安装的节点服务定义；调用方据此回落
// 默认数据目录。Windows 只接受已分类的两个 absent HRESULT，其他查询错误与
// 在册但损坏/归属不符的定义均带定义路径 fail loud。
var ErrNodeServiceNotFound = errors.New("node service definition not found")

// ServiceLocator 收拢「从已安装服务定义定位 node.json」的外部依赖：平台、
// 用户主目录与命令出口都可注入，测试不读真实 ~、不碰真实 schtasks。
type ServiceLocator struct {
	// Goos 平台分派；空用 runtime.GOOS。
	Goos string
	// HomeDir 是用户主目录（darwin plist 与 linux unit 路径的根）；空用
	// os.UserHomeDir。
	HomeDir string
	// Runner 是外部命令出口（windows 读 schtasks /Query /XML /HRESULT）；nil 用 os/exec。
	Runner CommandRunner
	// WindowsConfigPath 是派生任务名的来源路径（windows 分支读）：显式
	// config 场景由调用方传入；空用默认数据目录的 node.json（限制：自定义
	// data-dir 安装且无显式 config 时无法自动发现，错误信息引导补 --config，
	// #303 设计文档）。darwin/linux 不读。
	WindowsConfigPath string
}

func (loc ServiceLocator) goos() string {
	if loc.Goos != "" {
		return loc.Goos
	}
	return runtime.GOOS
}

func (loc ServiceLocator) homeDir() (string, error) {
	if loc.HomeDir != "" {
		return loc.HomeDir, nil
	}
	return os.UserHomeDir()
}

func (loc ServiceLocator) runner() CommandRunner {
	if loc.Runner != nil {
		return loc.Runner
	}
	return ExecCommandRunner{}
}

func writeGatewayDefinition(path, logPath string, def []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(path, def, 0o600); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}

func checkLocatedConfig(defPath, cfgPath string) (string, error) {
	if _, err := os.ReadFile(cfgPath); err != nil {
		return "", fmt.Errorf("node service definition %s points to an unreadable config %s: %w", defPath, cfgPath, err)
	}
	return cfgPath, nil
}
