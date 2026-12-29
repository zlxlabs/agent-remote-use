package hostsvc

import (
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// TaskRunFlag is emitted in scheduled task actions and registered by the CLI.
const TaskRunFlag = "--from-task"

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

// xmlEscape 做 XML/Plist 文本节点转义（& < > 三个必转义字符）；引号只在
// 属性值里需要转义，本文件的值都走元素文本，引号原样保留（Windows 任务
// 动作参数的带空格路径依赖字面引号）。
var xmlEscape = strings.NewReplacer(
	"&", "&amp;", "<", "&lt;", ">", "&gt;",
)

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

type windowsTaskXMLNode struct {
	XMLName  xml.Name
	Attrs    []xml.Attr           `xml:",any,attr"`
	Text     string               `xml:",chardata"`
	Children []windowsTaskXMLNode `xml:",any"`
}

type windowsTaskAction struct {
	Command    string
	ArUPath    string
	ConfigPath string
}

func validateWindowsTaskXML(def []byte) error {
	text, err := DecodeWindowsTaskXMLText(def)
	if err != nil {
		return err
	}
	decoder := xml.NewDecoder(bytes.NewReader(text))
	decoder.CharsetReader = func(_ string, input io.Reader) (io.Reader, error) { return input, nil }
	depth, roots, declarations := 0, 0, 0
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("task xml is not valid: %w", err)
		}
		switch value := token.(type) {
		case xml.StartElement:
			if depth == 0 {
				roots++
				if roots != 1 || value.Name.Local != "Task" {
					return fmt.Errorf("task xml must have exactly one Task root, got root %q", value.Name.Local)
				}
			}
			depth++
		case xml.EndElement:
			depth--
			if depth < 0 {
				return errors.New("task xml has an unmatched end element")
			}
		case xml.CharData:
			if depth == 0 && strings.TrimSpace(string(value)) != "" {
				return errors.New("task xml has non-whitespace text outside its root")
			}
		case xml.Comment:
			if depth == 0 {
				return errors.New("task xml allows only whitespace outside its root")
			}
		case xml.ProcInst:
			declarations++
			if depth != 0 || roots != 0 || value.Target != "xml" || declarations > 1 {
				return errors.New("task xml allows only one XML declaration before its root")
			}
		case xml.Directive:
			if depth == 0 {
				return errors.New("task xml allows only whitespace outside its root")
			}
		}
	}
	if roots != 1 || depth != 0 {
		return errors.New("task xml must have one complete Task root")
	}
	return nil
}

func ParseWindowsTaskAction(def []byte) (windowsTaskAction, error) {
	if err := validateWindowsTaskXML(def); err != nil {
		return windowsTaskAction{}, err
	}
	text, err := DecodeWindowsTaskXMLText(def)
	if err != nil {
		return windowsTaskAction{}, err
	}
	decoder := xml.NewDecoder(bytes.NewReader(text))
	decoder.CharsetReader = func(_ string, input io.Reader) (io.Reader, error) { return input, nil }
	var root windowsTaskXMLNode
	if err := decoder.Decode(&root); err != nil {
		return windowsTaskAction{}, fmt.Errorf("task xml is not valid: %w", err)
	}
	if root.XMLName.Local != "Task" {
		return windowsTaskAction{}, fmt.Errorf("task xml root is %q, want Task", root.XMLName.Local)
	}
	var actions []windowsTaskXMLNode
	for _, child := range root.Children {
		if child.XMLName.Local == "Actions" {
			actions = append(actions, child)
		}
	}
	if len(actions) != 1 || len(actions[0].Attrs) != 1 ||
		actions[0].Attrs[0].Name.Local != "Context" || actions[0].Attrs[0].Value != "Author" ||
		strings.TrimSpace(actions[0].Text) != "" || len(actions[0].Children) != 1 ||
		actions[0].Children[0].XMLName.Local != "Exec" {
		return windowsTaskAction{}, errors.New("task xml must contain exactly one generator Actions/Exec action")
	}
	exec := actions[0].Children[0]
	if len(exec.Attrs) != 0 || strings.TrimSpace(exec.Text) != "" || len(exec.Children) != 2 ||
		exec.Children[0].XMLName.Local != "Command" || exec.Children[1].XMLName.Local != "Arguments" {
		return windowsTaskAction{}, errors.New("task xml Exec must contain exactly Command then Arguments")
	}
	command, arguments := exec.Children[0], exec.Children[1]
	if len(command.Attrs) != 0 || len(command.Children) != 0 || len(arguments.Attrs) != 0 || len(arguments.Children) != 0 {
		return windowsTaskAction{}, errors.New("task xml Command/Arguments must be plain text")
	}
	if _, err := NormalizeWindowsConfigPath(command.Text); err != nil ||
		!strings.HasSuffix(strings.ToLower(strings.ReplaceAll(command.Text, "/", `\`)), `\conhost.exe`) {
		return windowsTaskAction{}, fmt.Errorf("task xml Command is not an absolute conhost path: %q", command.Text)
	}
	aruPath, configPath, err := parseWindowsTaskArguments(arguments.Text)
	if err != nil {
		return windowsTaskAction{}, err
	}
	if _, err := NormalizeWindowsConfigPath(aruPath); err != nil {
		return windowsTaskAction{}, fmt.Errorf("task xml ArUPath is not absolute: %w", err)
	}
	if _, err := WindowsNodeTaskName(configPath); err != nil {
		return windowsTaskAction{}, fmt.Errorf("task xml config path is invalid: %w", err)
	}
	return windowsTaskAction{Command: command.Text, ArUPath: aruPath, ConfigPath: configPath}, nil
}

func parseWindowsTaskArguments(arguments string) (aruPath, configPath string, err error) {
	const headlessPrefix = `--headless "`
	if !strings.HasPrefix(arguments, headlessPrefix) {
		return "", "", errors.New("task xml arguments must start with --headless and one quoted ArU path")
	}
	rest := arguments[len(headlessPrefix):]
	aruEnd := strings.IndexByte(rest, '"')
	if aruEnd <= 0 {
		return "", "", errors.New("task xml arguments have an empty or unterminated ArU path")
	}
	aruPath = rest[:aruEnd]
	rest = rest[aruEnd+1:]
	const configPrefix = ` node run --config "`
	if !strings.HasPrefix(rest, configPrefix) {
		return "", "", errors.New("task xml arguments must contain exactly node run --config after ArU path")
	}
	rest = rest[len(configPrefix):]
	configEnd := strings.IndexByte(rest, '"')
	if configEnd <= 0 {
		return "", "", errors.New("task xml arguments have an empty or unterminated config path")
	}
	configPath = rest[:configEnd]
	if rest[configEnd+1:] != " "+TaskRunFlag {
		return "", "", errors.New("task xml arguments contain non-generator flags or parameters")
	}
	return aruPath, configPath, nil
}

// ParseWindowsTaskConfigPath 接口保留给 locator 与归属核验；底层解析只接受生成器
// 的唯一启动动作，不从多段/多动作 XML 中挑一个看似可用的 config。
func ParseWindowsTaskConfigPath(def []byte) (string, error) {
	action, err := ParseWindowsTaskAction(def)
	if err != nil {
		return "", err
	}
	return action.ConfigPath, nil
}

// errWindowsTaskTriggersMissing 表示定义里没有 Triggers 元素。系统侧缺失
// Triggers 是「与期望不同」，必须以 /Create /F 收敛，不是解析错误（R4-3）。
var errWindowsTaskTriggersMissing = errors.New("task xml has no Triggers")

// WindowsTaskTriggersEquivalent 比较系统与期望定义的 Triggers 语义：触发器漂移
// 不得走 unchanged 快速路径，必须 /Create /F 收敛。比较 LogonTrigger UserId
// 与 TimeTrigger 间隔等关键字段的规范化文本；系统侧缺失 Triggers 视为不同，
// 期望侧缺失是生成器违约，fail loud。
func WindowsTaskTriggersEquivalent(actualDef, expectedDef []byte) (bool, error) {
	actual, err := extractWindowsTaskTriggers(actualDef)
	if errors.Is(err, errWindowsTaskTriggersMissing) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	expected, err := extractWindowsTaskTriggers(expectedDef)
	if err != nil {
		return false, err
	}
	return actual == expected, nil
}

func extractWindowsTaskTriggers(def []byte) (string, error) {
	root, err := decodeWindowsTaskRoot(def)
	if err != nil {
		return "", err
	}
	for _, child := range root.Children {
		if child.XMLName.Local == "Triggers" {
			return canonicalWindowsXMLNode(child), nil
		}
	}
	return "", errWindowsTaskTriggersMissing
}

// windowsTaskEnabledEquivalent 比较全局启用状态（Settings/Enabled）：任务被禁用
// 时动作和触发器都可能没变，但启动语义已变，必须 /Create /F 收敛。任一侧缺失
// Settings/Enabled 都按「与期望不同」处理（生成器恒写 true），不在这里 fail
// ——否则漂移会变成不收敛的错误（R4-3）。
func windowsTaskEnabledEquivalent(actualDef, expectedDef []byte) (bool, error) {
	actual, err := extractWindowsTaskEnabled(actualDef)
	if err != nil {
		return false, err
	}
	expected, err := extractWindowsTaskEnabled(expectedDef)
	if err != nil {
		return false, err
	}
	return actual == expected && expected == "true", nil
}

// extractWindowsTaskEnabled 取 Settings/Enabled 的规范化文本；缺失返回空串
// （不是错误）。Triggers 里的 <Enabled> 属于各触发器，不参与全局启用比较。
func extractWindowsTaskEnabled(def []byte) (string, error) {
	root, err := decodeWindowsTaskRoot(def)
	if err != nil {
		return "", err
	}
	for _, child := range root.Children {
		if child.XMLName.Local != "Settings" {
			continue
		}
		for _, setting := range child.Children {
			if setting.XMLName.Local == "Enabled" {
				return strings.ToLower(strings.TrimSpace(setting.Text)), nil
			}
		}
	}
	return "", nil
}

// decodeWindowsTaskRoot 校验并解码唯一 Task 根，供触发器/启用状态比较共用。
func decodeWindowsTaskRoot(def []byte) (windowsTaskXMLNode, error) {
	if err := validateWindowsTaskXML(def); err != nil {
		return windowsTaskXMLNode{}, err
	}
	text, err := DecodeWindowsTaskXMLText(def)
	if err != nil {
		return windowsTaskXMLNode{}, err
	}
	decoder := xml.NewDecoder(bytes.NewReader(text))
	decoder.CharsetReader = func(_ string, input io.Reader) (io.Reader, error) { return input, nil }
	var root windowsTaskXMLNode
	if err := decoder.Decode(&root); err != nil {
		return windowsTaskXMLNode{}, fmt.Errorf("task xml is not valid: %w", err)
	}
	return root, nil
}

func canonicalWindowsXMLNode(n windowsTaskXMLNode) string {
	var b strings.Builder
	b.WriteString("<" + n.XMLName.Local)
	attrs := append([]xml.Attr(nil), n.Attrs...)
	for i := range attrs {
		for j := i + 1; j < len(attrs); j++ {
			if attrs[j].Name.Local < attrs[i].Name.Local {
				attrs[i], attrs[j] = attrs[j], attrs[i]
			}
		}
	}
	for _, a := range attrs {
		b.WriteString(" " + a.Name.Local + "=" + strings.TrimSpace(a.Value))
	}
	b.WriteString(">" + strings.TrimSpace(n.Text))
	for _, c := range n.Children {
		b.WriteString(canonicalWindowsXMLNode(c))
	}
	b.WriteString("</" + n.XMLName.Local + ">")
	return b.String()
}

func windowsTaskActionEquivalent(actual, expected windowsTaskAction) (bool, error) {
	for _, pair := range [][2]string{
		{actual.Command, expected.Command},
		{actual.ArUPath, expected.ArUPath},
		{actual.ConfigPath, expected.ConfigPath},
	} {
		actualPath, err := NormalizeWindowsConfigPath(pair[0])
		if err != nil {
			return false, err
		}
		expectedPath, err := NormalizeWindowsConfigPath(pair[1])
		if err != nil {
			return false, err
		}
		if actualPath != expectedPath {
			return false, nil
		}
	}
	return true, nil
}

// DecodeWindowsTaskXMLText 按实际字节解码 Windows 任务定义。join 生成的 XML
// 文件是 UTF-16LE+BOM；真机 schtasks /Query /XML 管道输出则可能是无 BOM 的
// ASCII 字节，却声明 encoding="UTF-16"，且声明行后为 CR CR LF。除 UTF-16LE
// BOM 外只接受合法 UTF-8（含 UTF-8 BOM），不猜测控制台代码页；XML 解码器的
// CharsetReader 忽略声明标签，按已验证的 UTF-8 字节读取。两类 producer 都不
// 产出 UTF-16BE，故不认 BE BOM。
func DecodeWindowsTaskXMLText(def []byte) ([]byte, error) {
	if len(def) >= 2 && def[0] == 0xff && def[1] == 0xfe {
		if (len(def)-2)%2 != 0 {
			return nil, errors.New("task XML has an incomplete UTF-16LE code unit")
		}
		units := make([]uint16, (len(def)-2)/2)
		for i := range units {
			units[i] = binary.LittleEndian.Uint16(def[2+2*i:])
		}
		return []byte(string(utf16.Decode(units))), nil
	}
	if bytes.HasPrefix(def, []byte{0xef, 0xbb, 0xbf}) {
		def = def[3:]
	}
	if !utf8.Valid(def) {
		return nil, errors.New("计划任务 XML 编码无法识别，请用 `aru doctor --config <node.json>`")
	}
	return def, nil
}
