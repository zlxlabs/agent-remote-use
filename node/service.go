package node

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"runtime"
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
	// SystemDir 是 Windows 系统目录（System32）绝对路径，任务动作的 conhost
	// 用它拼绝对命令路径——与节点父身份校验比较的系统目录 conhost 同源
	// （cmd/aru/node_task_windows.go），生产与校验不会各指一个文件。空值用
	// 缺省 C:\Windows\System32（join 安装链在 Windows 上经 GetSystemDirectory
	// 填充真实值，#303 独立审查 F4——不再从 %SystemRoot% 拼接，环境变量与
	// 真实系统目录可能不一致）。只有 WindowsTaskXML 读它。
	SystemDir string
}

const (
	// nodeServiceLabel 是 launchd label（plist 文件名同源）。
	nodeServiceLabel = "com.zlxlabs.aru-node"
	// nodeServiceName 是 systemd user unit 基名，也是 Windows 旧版固定任务
	// 名（#303 起 Windows 任务名改用 WindowsNodeTaskName 派生；检测到本名
	// 任务在册即旧版安装，PR1 只 fail loud 不迁移）。
	nodeServiceName = "aru-node"
	// NodeTokenLeavingSuffix 是 leave 封存令牌的后缀：<TokenFile>+本后缀。
	// 节点准入见该文件存在即拒绝上线（cmd/aru/main.go），leave 重跑用它
	// 兜底读取待吊销令牌（cmd/aru/leave.go）。
	NodeTokenLeavingSuffix = ".leaving"
)

// TaskRunFlag 是 Windows 计划任务动作附加的内部启动开关（--from-task）。
// 生产者是 WindowsTaskXML（追加进动作参数），消费者是 cmd/aru `node run`
// 用同一常量注册同名 flag：两端经常量共享，生成与解析不会各自漂移。开关
// 只在 Windows 生效——计划任务模式下节点跟随真实父进程退出，并把
// stdout/stderr 接管进数据目录日志（cmd/aru/node_task_windows.go）。
const TaskRunFlag = "--from-task"

// WindowsNodeTaskName 从 node.json 绝对路径稳定派生本安装的 Windows 计划
// 任务名：aru-node-<规范化路径 sha256 前 16 hex>。派生只依赖输入字符串，
// 跨平台确定（Linux CI 可测试）；规范化按 Windows 路径语义纯字符串处理——
// `/` 折叠为 `\`、合并重复分隔符、去尾分隔符、保留大小写——
// 同一物理路径的分隔符/尾斜杠写法收敛到同一名字；大小写由 resolver 归一到真实大小写，避免不同安装
// 共用固定名 aru-node（#303）。物理别名（8.3 短名、subst/junction、盘符/UNC 形态差异）由 resolver 在副作用前归一或拒绝，扩展前缀与相对/点段拒绝。调用方必须先过 ResolveWindowsInstallIdentity。已知向量：
// C:\Users\alice\AppData\Local\aru\node\node.json → aru-node-caf158252e71ef1d
// \\srv\share\aru\node\node.json → aru-node-46a9748674569997
// （保留大小写哈希；独立于生成器实现，改动算法必须同步改向量，见 node/service_identity_test.go）。
func WindowsNodeTaskName(configPath string) (string, error) {
	normalized, err := normalizeWindowsConfigPath(configPath)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(normalized))
	return "aru-node-" + hex.EncodeToString(sum[:8]), nil
}

// normalizeWindowsConfigPath 验证绝对路径并收敛分隔符、重复分隔符、尾分隔符
// ，保留大小写。Windows 路径用纯字符串解析，使该派生算法可在 Linux CI 锁定。
func normalizeWindowsConfigPath(p string) (string, error) {
	original := p
	p = strings.ReplaceAll(p, "/", `\`)
	if strings.HasPrefix(p, `\\?\`) || strings.HasPrefix(p, `\\.\`) {
		return "", fmt.Errorf("windows config path must not use an extended path prefix: %q", original)
	}
	unc := strings.HasPrefix(p, `\\`)
	driveLetter := len(p) > 0 && (p[0] >= 'A' && p[0] <= 'Z' || p[0] >= 'a' && p[0] <= 'z')
	drive := len(p) >= 3 && driveLetter && p[1] == ':' && p[2] == '\\'
	posixAbsolute := runtime.GOOS != "windows" && filepath.IsAbs(original)
	// Linux CI 模拟：已规范化的 `\tmp\...`（单前导反斜杠）再次进入时仍视为
	// 同一模拟身份，保证 Resolve→WindowsNodeTaskName 双重规范化幂等。
	simulatedNormalized := runtime.GOOS != "windows" && len(p) > 0 && p[0] == '\\' && !unc && !drive
	if !unc && !drive && !posixAbsolute && !simulatedNormalized {
		return "", fmt.Errorf("windows config path must be absolute: %q", original)
	}
	if (posixAbsolute || simulatedNormalized) && !unc && !drive {
		p = `\` + strings.TrimLeft(p, `\`)
	}
	body := p
	if drive {
		body = p[3:]
	} else if unc || posixAbsolute || simulatedNormalized {
		body = strings.TrimLeft(p, `\`)
	}
	parts := make([]string, 0)
	for _, segment := range strings.Split(body, `\`) {
		switch segment {
		case "":
			continue
		case ".", "..":
			return "", fmt.Errorf("windows config path must not contain %q segments: %q", segment, original)
		default:
			parts = append(parts, segment)
		}
	}
	if unc && len(parts) < 2 {
		return "", fmt.Errorf("UNC config path must include a server and share: %q", original)
	}
	joined := strings.Join(parts, `\`)
	if unc {
		return `\\` + joined, nil
	}
	if drive {
		return p[:2] + `\` + joined, nil
	}
	return `\` + joined, nil
}

// WindowsConhostPath 拼任务动作与父身份校验共用的系统目录 conhost 绝对
// 路径；systemDir 空用缺省 C:\Windows\System32（真机 19044 已验证形状）。
// 不用 filepath.Join：生成器在任意构建平台运行，拼接必须恒用 Windows
// 分隔符（纯函数，Linux CI 字节级测试的前提）。
func WindowsConhostPath(systemDir string) string {
	if systemDir == "" {
		systemDir = `C:\Windows\System32`
	}
	return strings.TrimRight(systemDir, `\`) + `\conhost.exe`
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
		// 非 Windows 宿主：Linux/macOS 测试用真实宿主绝对路径驱动 windows
		// 生成器与 join 的真实发布流程（R4-1/R4-2 要求正式测试穿真实
		// publishWindowsNodeTask，而宿主绝对路径才落得到真实目录）。生产
		// Windows 恒走上面的盘符/UNC 分支，模拟分支不改变其行为。
		return runtime.GOOS != "windows" && filepath.IsAbs(p)
	}
	return filepath.IsAbs(p)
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
// 任务动作是真启动链 `<系统目录绝对 conhost> --headless <aru> node run
// --config <cfg> --from-task`（#303）：conhost 保留（#256 不弹窗口），cmd /c
// 与 shell 重定向移除，调度器跟踪到 conhost → aru 父子链；日志由节点接管。
// conhost 写系统目录绝对路径（WindowsConhostPath）：与节点父身份校验比较的
// 路径同源（#304 顾问发现——相对 conhost.exe 在生产与校验两侧可能解析到
// 不同文件）。conhost 只出现在 Command（外层）；Arguments 直接以
// --headless "<aru>" 开始——再写一个 conhost 会让外层把它当客户命令启动
// （#303 独立审查 F4，实际 /XML 字节取证）。
func WindowsTaskXML(spec ServiceSpec) ([]byte, error) {
	if err := validateSpec("windows", spec); err != nil {
		return nil, err
	}
	arguments := fmt.Sprintf(`--headless "%s" node run --config "%s" %s`,
		spec.ArUPath, spec.ConfigPath, TaskRunFlag)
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
      <Command>%s</Command>
      <Arguments>%s</Arguments>
    </Exec>
  </Actions>
</Task>
`, xmlEscape.Replace(spec.User), xmlEscape.Replace(WindowsConhostPath(spec.SystemDir)), xmlEscape.Replace(arguments))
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
