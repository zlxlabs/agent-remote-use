package node

import (
	"encoding/binary"
	"fmt"
	"path/filepath"
	"strings"
	"unicode/utf16"
)

// 本文件生成三平台常驻服务的定义（LaunchAgent plist / 计划任务 XML /
// systemd user unit）。生成是纯函数、无构建标签，三平台都能在 Linux CI 上
// 做字节级测试；安装编排（写盘、调 launchctl/schtasks/systemctl）在
// service_install.go 与各平台文件里。
//
// 锁定决策：启动命令只能是 `<aru 绝对路径> node run --config <node.json 绝对
// 路径>`；Windows 计划任务动作外包 conhost --headless 并追加内部开关
// TaskRunFlag（#303）。ServiceSpec 只有路径，没有令牌、网关地址与 pin——节点
// 令牌只在 node.token（服务定义经 --config 引用 node.json，node.json 再引用
// node.token），因此生成器在结构上无法把秘密写进服务定义。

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
}

const (
	// nodeServiceLabel 是 launchd label（plist 文件名同源）。
	nodeServiceLabel = "com.zlxlabs.aru-node"
	// nodeServiceName 是 Windows 计划任务名与 systemd user unit 基名。
	nodeServiceName = "aru-node"
)

// TaskRunFlag 是 Windows 计划任务动作附加的内部启动开关（--from-task）。
// 生产者是 WindowsTaskXML（追加进动作参数），消费者是 cmd/aru `node run`
// 用同一常量注册同名 flag：两端经常量共享，生成与解析不会各自漂移。开关
// 只在 Windows 生效——计划任务模式下节点跟随真实父进程退出，并把
// stdout/stderr 接管进数据目录日志（cmd/aru/node_task_windows.go）。
const TaskRunFlag = "--from-task"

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
		return len(p) >= 3 && p[1] == ':' && (p[2] == '\\' || p[2] == '/')
	}
	return filepath.IsAbs(p)
}

// windowsQuoteArg 按 CreateProcess/CommandLineToArgvW 原生规则为参数加
// 引号：外层始终包一对引号（路径参数统一形状，空格、&、Unicode 都是普通
// 字符，不经 cmd 所以没有 shell 语义）；参数内的引号与紧邻的反斜杠按
// 「2n+1 个反斜杠 + 引号」转义，结尾反斜杠在闭引号前加倍。
func windowsQuoteArg(arg string) string {
	var b strings.Builder
	b.WriteByte('"')
	slashes := 0
	for _, r := range arg {
		switch r {
		case '\\':
			slashes++
			b.WriteByte('\\')
		case '"':
			b.WriteString(strings.Repeat(`\`, 2*slashes+1))
			slashes = 0
			b.WriteByte('"')
		default:
			slashes = 0
			b.WriteRune(r)
		}
	}
	if slashes > 0 {
		b.WriteString(strings.Repeat(`\`, slashes))
	}
	b.WriteByte('"')
	return b.String()
}

// xmlEscape 做 XML/Plist 文本节点转义（& < > 三个必转义字符）；引号只在
// 属性值里需要转义，本文件的值都走元素文本，引号原样保留（Windows 任务
// 动作参数的带空格路径依赖字面引号）。
var xmlEscape = strings.NewReplacer(
	"&", "&amp;", "<", "&lt;", ">", "&gt;",
)

// LaunchAgentPlist 生成 macOS LaunchAgent 定义（RunAtLoad + KeepAlive：
// 登录自启、进程退出即被 launchd 拉回）。stdout/stderr 经 StandardOutPath /
// StandardErrorPath 落到数据目录的 logs/ 下。
func LaunchAgentPlist(spec ServiceSpec) ([]byte, error) {
	if err := validateSpec("darwin", spec); err != nil {
		return nil, err
	}
	outLog, errLog := NodeLogPaths("darwin", spec.DataDir)
	var b strings.Builder
	fmt.Fprintf(&b, `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>%s</string>
	<key>ProgramArguments</key>
	<array>
		<string>%s</string>
		<string>node</string>
		<string>run</string>
		<string>--config</string>
		<string>%s</string>
	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>StandardOutPath</key>
	<string>%s</string>
	<key>StandardErrorPath</key>
	<string>%s</string>
</dict>
</plist>
`, xmlEscape.Replace(nodeServiceLabel), xmlEscape.Replace(spec.ArUPath), xmlEscape.Replace(spec.ConfigPath), xmlEscape.Replace(outLog), xmlEscape.Replace(errLog))
	return []byte(b.String()), nil
}

// WindowsTaskXML 生成 schtasks /XML 用的任务定义：LogonTrigger（登录自启）
// + TimeTrigger（StartBoundary 固定为过去时刻，每分钟重复）：节点进程因
// 任何原因退出后，下一分钟由任务计划程序重新拉起——保活由任务计划程序
// 承担，与 darwin KeepAlive、systemd Restart=always 对等（#81）。任务计划
// 程序的 RestartOnFailure 对动作自行退出无效（#81 真机实测），所以不用它。
// MultipleInstancesPolicy=IgnoreNew 保证动作长时间运行时不因重复触发起
// 第二个实例。InteractiveToken（交互会话运行，非 SYSTEM）；ExecutionTimeLimit
// PT0S 取消默认 72 小时上限（节点是常驻进程）。LogonTrigger 的 UserId 绑定
// spec.User：不带 UserId 是「任何用户登录」触发器，普通账户无权创建（#249）。
//
// 任务动作是 `conhost.exe --headless <aru> node run --config <cfg>
// --from-task`（#303）：conhost 保留——19044 真机已验证它不弹可见窗口
// （#256）；cmd /c 与 shell 重定向移除，调度器因此跟踪到 conhost → aru 两层
// 的真实父子链，日志改由节点在任务模式下自行追加写（NodeLogPaths）。参数
// 引号走 CreateProcess 原生规则（windowsQuoteArg），不依赖 cmd 的剥引号行为。
func WindowsTaskXML(spec ServiceSpec) ([]byte, error) {
	if err := validateSpec("windows", spec); err != nil {
		return nil, err
	}
	arguments := strings.Join([]string{
		"--headless",
		windowsQuoteArg(spec.ArUPath),
		"node", "run", "--config",
		windowsQuoteArg(spec.ConfigPath),
		TaskRunFlag,
	}, " ")
	var b strings.Builder
	fmt.Fprintf(&b, `<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo>
    <Description>aru device node (installed by aru join)</Description>
  </RegistrationInfo>
  <Triggers>
    <LogonTrigger>
      <Enabled>true</Enabled>
      <UserId>%s</UserId>
    </LogonTrigger>
    <TimeTrigger>
      <Enabled>true</Enabled>
      <StartBoundary>2000-01-01T00:00:00</StartBoundary>
      <Repetition>
        <Interval>PT1M</Interval>
        <StopAtDurationEnd>false</StopAtDurationEnd>
      </Repetition>
    </TimeTrigger>
  </Triggers>
  <Principals>
    <Principal id="Author">
      <LogonType>InteractiveToken</LogonType>
      <RunLevel>LeastPrivilege</RunLevel>
    </Principal>
  </Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <AllowStartOnDemand>true</AllowStartOnDemand>
    <Enabled>true</Enabled>
    <Hidden>false</Hidden>
    <RunOnlyIfIdle>false</RunOnlyIfIdle>
    <WakeToRun>false</WakeToRun>
    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
    <Priority>7</Priority>
  </Settings>
  <Actions Context="Author">
    <Exec>
      <Command>conhost.exe</Command>
      <Arguments>%s</Arguments>
    </Exec>
  </Actions>
</Task>
`, xmlEscape.Replace(spec.User), xmlEscape.Replace(arguments))
	units := utf16.Encode([]rune(b.String()))
	def := make([]byte, 2+2*len(units))
	def[0], def[1] = 0xff, 0xfe
	for i, unit := range units {
		binary.LittleEndian.PutUint16(def[2+2*i:], unit)
	}
	return def, nil
}

// SystemdUnit 生成 systemd user unit：enable --now 即登录自启（user 实例的
// default.target 随用户会话起）；Restart=always 对应 LaunchAgent 的
// KeepAlive；stdout/stderr 用 append: 落到数据目录日志。ExecStart 的两个
// 路径加引号以容忍路径中的空格（append: 路径不支持引号，缺省数据目录不含
// 空格）。
func SystemdUnit(spec ServiceSpec) ([]byte, error) {
	if err := validateSpec("linux", spec); err != nil {
		return nil, err
	}
	outLog, errLog := NodeLogPaths("linux", spec.DataDir)
	var b strings.Builder
	fmt.Fprintf(&b, `[Unit]
Description=aru device node

[Service]
ExecStart="%s" node run --config "%s"
Restart=always
RestartSec=5
StandardOutput=append:%s
StandardError=append:%s

[Install]
WantedBy=default.target
`, spec.ArUPath, spec.ConfigPath, outLog, errLog)
	return []byte(b.String()), nil
}
