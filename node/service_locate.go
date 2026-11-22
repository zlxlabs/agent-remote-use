package node

import (
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// 从本机已安装的节点服务定义反解实际使用的 node.json 路径。join 是
// producer：service.go 的三个生成器把 `--config <绝对路径>` 写进定义；
// doctor（与后续的上游回环检查）是 consumer：本文件把同一个 --config 解出
// 来。解析输入在测试里一律取生成器真实产出的字节，不手写形状。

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
	return execCommandRunner{}
}

// InstalledNodeConfigPath 从已安装节点服务定义解析实际使用的 node.json 绝对
// 路径：darwin 读 LaunchAgent plist 的 ProgramArguments，linux 读 systemd
// user unit 的 ExecStart，windows 经 `schtasks /Query /TN <派生名> /XML /HRESULT`
// 读任务动作 Arguments。三种定义都是 join 写出的 `<aru> node run --config
// <abs>` 形状。
//
// windows 分支先探测旧版固定任务名：在册 → legacy fail loud（PR1 不迁移，
// 调用方不得回落默认目录）；查询故障也 fail loud（这里是「不碰旧安装」守卫，
// 与退出证明无关）。随后按 WindowsConfigPath 派生名查询：任务不在册返回
// ErrNodeServiceNotFound（errors.Is 判别，调用方回落默认数据目录）；定义存在
// 但解析不出 --config、或指向的文件不可读时返回带定义路径的错误。
func InstalledNodeConfigPath(loc ServiceLocator) (string, error) {
	goos := loc.goos()
	var defPath string
	var read func() ([]byte, error)
	switch goos {
	case "darwin":
		home, err := loc.homeDir()
		if err != nil {
			return "", err
		}
		defPath = filepath.Join(home, "Library", "LaunchAgents", nodeServiceLabel+".plist")
		read = func() ([]byte, error) { return os.ReadFile(defPath) }
	case "linux":
		home, err := loc.homeDir()
		if err != nil {
			return "", err
		}
		defPath = filepath.Join(home, ".config", "systemd", "user", nodeServiceName+".service")
		read = func() ([]byte, error) { return os.ReadFile(defPath) }
	case "windows":
		runner := loc.runner()
		legacy, err := LegacyWindowsNodeTaskPresent(runner)
		if err != nil {
			return "", err
		}
		if legacy {
			return "", ErrLegacyWindowsNode
		}
		source := loc.WindowsConfigPath
		if source == "" {
			defaultDir, derr := DefaultNodeDataDir()
			if derr != nil {
				return "", derr
			}
			source = filepath.Join(defaultDir, NodeConfigFilename)
		}
		taskName, err := WindowsNodeTaskName(source)
		if err != nil {
			return "", err
		}
		defPath = "scheduled task " + taskName
		out, err := queryWindowsTaskDefinition(runner, taskName)
		if err != nil {
			return "", err
		}
		if out == nil {
			return "", fmt.Errorf("%w: %s", ErrNodeServiceNotFound, defPath)
		}
		locatedConfig, err := parseWindowsTaskConfigPath(out)
		if err != nil {
			return "", fmt.Errorf("node service definition %s: %w", defPath, err)
		}
		locatedTaskName, err := WindowsNodeTaskName(locatedConfig)
		if err != nil {
			return "", fmt.Errorf("node service definition %s has invalid config %q: %w", defPath, locatedConfig, err)
		}
		if locatedTaskName != taskName {
			return "", fmt.Errorf("node service definition %s points at config %q with a different derived task identity", defPath, locatedConfig)
		}
		read = func() ([]byte, error) { return out, nil }
	default:
		return "", fmt.Errorf("unsupported platform %s", goos)
	}
	def, err := read()
	if err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("%w: %s", ErrNodeServiceNotFound, defPath)
		}
		return "", fmt.Errorf("node service definition %s is not readable: %w", defPath, err)
	}
	cfgPath, err := parseNodeServiceConfigPath(goos, def)
	if err != nil {
		return "", fmt.Errorf("node service definition %s: %w", defPath, err)
	}
	if _, err := os.ReadFile(cfgPath); err != nil {
		return "", fmt.Errorf("node service definition %s points to an unreadable config %s: %w",
			defPath, cfgPath, err)
	}
	return cfgPath, nil
}

// parseNodeServiceConfigPath 按平台从定义字节解析 --config 的值；三个解析器
// 都只认生成器写出的形状，其余形状一律报错（fail fast，不猜测）。
func parseNodeServiceConfigPath(goos string, def []byte) (string, error) {
	switch goos {
	case "darwin":
		return parseLaunchAgentConfigPath(def)
	case "windows":
		return parseWindowsTaskConfigPath(def)
	default:
		return parseSystemdUnitConfigPath(def)
	}
}

// plistNode 是 plist dict 的平铺节点：key/value 是同级兄弟元素，「key 的
// 下一个节点是值」即 plist 语义；array 节点的直接 string 子元素收进 Strings。
type plistNode struct {
	XMLName xml.Name
	Text    string   `xml:",chardata"`
	Strings []string `xml:"string"`
}

type launchAgentDoc struct {
	Dict struct {
		Nodes []plistNode `xml:",any"`
	} `xml:"dict"`
}

// parseLaunchAgentConfigPath 从 LaunchAgent plist 的 ProgramArguments 取
// --config 的下一个元素；xml.Unmarshal 同时完成 &amp; 等实体的反转义。
func parseLaunchAgentConfigPath(def []byte) (string, error) {
	var doc launchAgentDoc
	if err := xml.Unmarshal(def, &doc); err != nil {
		return "", fmt.Errorf("launch agent plist is not valid xml: %w", err)
	}
	nodes := doc.Dict.Nodes
	for i, n := range nodes {
		if n.XMLName.Local != "key" || n.Text != "ProgramArguments" {
			continue
		}
		if i+1 >= len(nodes) || nodes[i+1].XMLName.Local != "array" {
			return "", errors.New("plist has no array value after key ProgramArguments")
		}
		args := nodes[i+1].Strings
		for j, a := range args {
			if a != "--config" {
				continue
			}
			if j+1 >= len(args) {
				return "", errors.New("plist ProgramArguments has no value after --config")
			}
			return args[j+1], nil
		}
		return "", errors.New("plist ProgramArguments has no --config argument")
	}
	return "", errors.New("plist has no ProgramArguments key")
}

// parseConfigArgFromAction 取 `--config "<路径>"` 中双引号包裹的值；
// SystemdUnit 与 WindowsTaskXML 生成器都保证这个形状，缺失或未闭合按坏
// 定义报错。
func parseConfigArgFromAction(action string) (string, error) {
	const marker = `--config "`
	idx := strings.Index(action, marker)
	if idx < 0 {
		return "", fmt.Errorf("service action %q has no %s<absolute path>\"", action, marker)
	}
	rest := action[idx+len(marker):]
	end := strings.IndexByte(rest, '"')
	if end < 0 {
		return "", fmt.Errorf("service action %q has an unterminated --config value", action)
	}
	return rest[:end], nil
}

func parseSystemdUnitConfigPath(def []byte) (string, error) {
	for _, line := range strings.Split(string(def), "\n") {
		if rest, ok := strings.CutPrefix(line, "ExecStart="); ok {
			return parseConfigArgFromAction(rest)
		}
	}
	return "", errors.New("unit has no ExecStart line")
}

type windowsTaskDoc struct {
	Arguments string `xml:"Actions>Exec>Arguments"`
}

func validateWindowsTaskXML(def []byte) error {
	text, err := decodeWindowsTaskXMLText(def)
	if err != nil {
		return err
	}
	decoder := xml.NewDecoder(bytes.NewReader(text))
	decoder.CharsetReader = func(_ string, input io.Reader) (io.Reader, error) {
		return input, nil
	}
	var root xml.Name
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("task xml is not valid: %w", err)
		}
		if start, ok := token.(xml.StartElement); ok && root.Local == "" {
			root = start.Name
		}
	}
	if root.Local != "Task" {
		return fmt.Errorf("task xml root is %q, want Task", root.Local)
	}
	return nil
}

// parseWindowsTaskConfigPath 从计划任务定义取 Exec 动作 Arguments 里的
// --config 值；Arguments 在 XML 元素文本里，引号原样保留、实体经 Unmarshal
// 反转义（与 WindowsTaskXML 的转义互为逆操作）。
func parseWindowsTaskConfigPath(def []byte) (string, error) {
	text, err := decodeWindowsTaskXMLText(def)
	if err != nil {
		return "", err
	}
	decoder := xml.NewDecoder(bytes.NewReader(text))
	decoder.CharsetReader = func(_ string, input io.Reader) (io.Reader, error) {
		return input, nil
	}
	var doc windowsTaskDoc
	if err := decoder.Decode(&doc); err != nil {
		return "", fmt.Errorf("task xml is not valid: %w", err)
	}
	if doc.Arguments == "" {
		return "", errors.New("task xml has no Exec action arguments")
	}
	return parseConfigArgFromAction(doc.Arguments)
}

// decodeWindowsTaskXMLText 按实际字节解码 Windows 任务定义。join 生成的 XML
// 文件是 UTF-16LE+BOM；真机 schtasks /Query /XML 管道输出则可能是无 BOM 的
// ASCII 字节，却声明 encoding="UTF-16"，且声明行后为 CR CR LF。除 UTF-16LE
// BOM 外只接受合法 UTF-8（含 UTF-8 BOM），不猜测控制台代码页；XML 解码器的
// CharsetReader 忽略声明标签，按已验证的 UTF-8 字节读取。两类 producer 都不
// 产出 UTF-16BE，故不认 BE BOM。
func decodeWindowsTaskXMLText(def []byte) ([]byte, error) {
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
