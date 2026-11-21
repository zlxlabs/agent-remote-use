package node

import (
	"bytes"
	"encoding/binary"
	"encoding/xml"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"
)

// decodeUTF16LE 把 WindowsTaskXML 的输出（UTF-16LE + BOM）解回文本；
// golden 与安装流程的跨边界断言共用。缺 BOM 或字节长度为奇数直接失败。
func decodeUTF16LE(t *testing.T, def []byte) string {
	t.Helper()
	if len(def) < 2 || def[0] != 0xff || def[1] != 0xfe {
		t.Fatalf("task XML does not start with UTF-16LE BOM: % x", def[:min(len(def), 2)])
	}
	if (len(def)-2)%2 != 0 {
		t.Fatalf("task XML has odd UTF-16LE byte length: %d", len(def)-2)
	}
	units := make([]uint16, (len(def)-2)/2)
	for i := range units {
		units[i] = binary.LittleEndian.Uint16(def[2+2*i:])
	}
	return string(utf16.Decode(units))
}

// golden 测试路径取自三平台真实缺省布局：macOS 数据目录带空格（Application
// Support），Windows aru 路径带空格（Program Files），Linux 全部无空格。
var (
	goldenDarwinSpec = ServiceSpec{
		ArUPath:    "/usr/local/bin/aru",
		ConfigPath: "/Users/alice/Library/Application Support/aru/node/node.json",
		DataDir:    "/Users/alice/Library/Application Support/aru/node",
	}
	goldenWindowsSpec = ServiceSpec{
		ArUPath:    `C:\Program Files\aru\aru.exe`,
		ConfigPath: `C:\Users\alice\AppData\Local\aru\node\node.json`,
		DataDir:    `C:\Users\alice\AppData\Local\aru\node`,
		User:       `ARUNET\alice`,
	}
	goldenLinuxSpec = ServiceSpec{
		ArUPath:    "/usr/local/bin/aru",
		ConfigPath: "/home/alice/.local/share/aru/node/node.json",
		DataDir:    "/home/alice/.local/share/aru/node",
	}
)

// 断言定义里没有令牌、网关地址、pin 的形状。定义的输入只有路径，这里是
// 把「结构上无法泄漏」落成可见的回归防线：有人往生成器里加进秘密来源时变红。
func assertNoSecretsInDefinition(t *testing.T, def []byte) {
	t.Helper()
	s := string(def)
	for _, marker := range []string{"https://", "gateway_pin", "node.token", "sha256:"} {
		if strings.Contains(s, marker) {
			t.Fatalf("service definition leaks %q:\n%s", marker, s)
		}
	}
}

// 三平台各一份字节级 golden：启动命令是 `aru node run --config <abs>`；
// Windows 任务动作是真启动链 conhost --headless → aru（无 cmd、无 shell
// 重定向，#303）；stdout/stderr 路径不再出现在 Windows 定义里（节点自行
// 接管）；不含令牌、网关地址、pin。
func TestGoldenLaunchAgentPlist(t *testing.T) {
	def, err := LaunchAgentPlist(goldenDarwinSpec)
	if err != nil {
		t.Fatal(err)
	}
	want := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>com.zlxlabs.aru-node</string>
	<key>ProgramArguments</key>
	<array>
		<string>/usr/local/bin/aru</string>
		<string>node</string>
		<string>run</string>
		<string>--config</string>
		<string>/Users/alice/Library/Application Support/aru/node/node.json</string>
	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>StandardOutPath</key>
	<string>/Users/alice/Library/Application Support/aru/node/logs/node.out.log</string>
	<key>StandardErrorPath</key>
	<string>/Users/alice/Library/Application Support/aru/node/logs/node.err.log</string>
</dict>
</plist>
`
	if string(def) != want {
		t.Fatalf("plist mismatch:\n got:\n%s\nwant:\n%s", def, want)
	}
	assertNoSecretsInDefinition(t, def)
}

// 三平台 golden 之一：LogonTrigger 带 UserId 绑定 spec.User（去掉 UserId
// 输出时本测试变红，#249）。
func TestGoldenWindowsTaskXML(t *testing.T) {
	def, err := WindowsTaskXML(goldenWindowsSpec)
	if err != nil {
		t.Fatal(err)
	}
	got := decodeUTF16LE(t, def)
	want := `<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo>
    <Description>aru device node (installed by aru join)</Description>
  </RegistrationInfo>
  <Triggers>
    <LogonTrigger>
      <Enabled>true</Enabled>
      <UserId>ARUNET\alice</UserId>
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
      <Arguments>--headless "C:\Program Files\aru\aru.exe" node run --config "C:\Users\alice\AppData\Local\aru\node\node.json" --from-task</Arguments>
    </Exec>
  </Actions>
</Task>
`
	if got != want {
		t.Fatalf("task xml mismatch:\n got:\n%s\nwant:\n%s", got, want)
	}
	assertNoSecretsInDefinition(t, []byte(got))
}

// TestInstallWindowsPersistsHeadlessTask 跨过安装器写文件并交给 schtasks 的边界：
// 持久化文件与 schtasks 实际读取的临时 XML 都必须是 conhost --headless 直启
// aru 的动作，没有 cmd /c 与 shell 重定向。改回 cmd.exe Exec 或破坏 XML 文件
// 发布时本测试变红。
func TestInstallWindowsPersistsHeadlessTask(t *testing.T) {
	spec, dir := hostSpec(t, `C:\Program Files\aru\aru.exe`, `C:\Users\alice\AppData\Local\aru\node\node.json`)
	runner := &windowsXMLRunner{}
	result, err := InstallNodeService(ServiceInstallOptions{
		ArUPath: spec.ArUPath, ConfigPath: spec.ConfigPath, DataDir: dir,
		Goos: "windows", User: spec.User, Runner: runner,
	})
	if err != nil {
		t.Fatal(err)
	}
	if wantPath := filepath.Join(dir, nodeServiceName+".task.xml"); result.DefinitionPath != wantPath {
		t.Fatalf("definition path = %q, want %q", result.DefinitionPath, wantPath)
	}
	written, err := os.ReadFile(result.DefinitionPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(runner.xmlPayloads) != 1 {
		t.Fatalf("schtasks /XML payload count = %d, want 1", len(runner.xmlPayloads))
	}
	if !bytes.Equal(written, runner.xmlPayloads[0]) {
		t.Fatalf("persisted XML bytes differ from schtasks payload")
	}
	decoded := decodeUTF16LE(t, written)
	if !strings.Contains(decoded, "<Command>conhost.exe</Command>") ||
		!strings.Contains(decoded, `<Arguments>--headless "C:\Program Files\aru\aru.exe" node run --config`) {
		t.Fatalf("installed schtasks XML does not start headlessly without cmd:\n%s", decoded)
	}
	if strings.Contains(decoded, "cmd.exe") || strings.Contains(decoded, "&gt;&gt;") {
		t.Fatalf("installed schtasks XML still wraps cmd /c shell redirection:\n%s", decoded)
	}
}

// parseWindowsCommandLine 按 Microsoft CommandLineToArgvW 文档规则把动作
// Arguments 拆回 argv，用于在 Linux 上核对生成器产出与 CreateProcess 的真实
// 消费形状：空格/制表符在引号外分隔；n 个反斜杠后跟引号时奇数个变成字面
// 引号、偶数个减半并切换引号态；段尾反斜杠原样。不保留空引号参数（生成器
// 不产出该形状）。
func parseWindowsCommandLine(line string) []string {
	var args []string
	var b strings.Builder
	slashes := 0
	inQuotes := false
	for _, r := range line {
		switch {
		case r == '\\':
			slashes++
		case r == '"':
			odd := slashes%2 == 1
			b.WriteString(strings.Repeat(`\`, slashes/2))
			slashes = 0
			if odd {
				b.WriteByte('"')
			} else {
				inQuotes = !inQuotes
			}
		case (r == ' ' || r == '\t') && !inQuotes:
			if slashes > 0 {
				b.WriteString(strings.Repeat(`\`, slashes))
				slashes = 0
			}
			if b.Len() > 0 {
				args = append(args, b.String())
				b.Reset()
			}
		default:
			if slashes > 0 {
				b.WriteString(strings.Repeat(`\`, slashes))
				slashes = 0
			}
			b.WriteRune(r)
		}
	}
	if slashes > 0 {
		b.WriteString(strings.Repeat(`\`, slashes))
	}
	if b.Len() > 0 {
		args = append(args, b.String())
	}
	return args
}

// TestWindowsTaskXMLArgvCrossBoundary 跨真实消费边界核对动作参数：生成器
// 产出的 UTF-16 任务 XML 解出 Command/Arguments 后，按 CreateProcess 的
// CommandLineToArgvW 文档规则必须还原出传给 Windows 节点的 argv。config
// 路径含空格、& 与 Unicode；改坏引号规则、漏掉内部开关或回退 cmd /c 都会
// 变红。窗口与否不由静态测试声称（#256 已真机验证）。
func TestWindowsTaskXMLArgvCrossBoundary(t *testing.T) {
	spec := goldenWindowsSpec
	spec.ConfigPath = `C:\Users\李雷 & 阿花\AppData\Local\aru\节点\node.json`
	def, err := WindowsTaskXML(spec)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Command   string `xml:"Actions>Exec>Command"`
		Arguments string `xml:"Actions>Exec>Arguments"`
	}
	// 声明仍写 encoding="UTF-16"（与真实任务定义一致），消费方（
	// parseWindowsTaskConfigPath 同款）用 CharsetReader 忽略声明、按已解码
	// 的 UTF-8 文本读。
	decoder := xml.NewDecoder(bytes.NewReader([]byte(decodeUTF16LE(t, def))))
	decoder.CharsetReader = func(_ string, input io.Reader) (io.Reader, error) { return input, nil }
	if err := decoder.Decode(&doc); err != nil {
		t.Fatal(err)
	}
	if doc.Command != "conhost.exe" {
		t.Fatalf("Command = %q, want conhost.exe", doc.Command)
	}
	want := []string{"--headless", spec.ArUPath, "node", "run", "--config", spec.ConfigPath, TaskRunFlag}
	if got := parseWindowsCommandLine(doc.Arguments); !slices.Equal(got, want) {
		t.Fatalf("argv = %q, want %q", got, want)
	}
	// 默认定位读同一个新形状动作：& 与 Unicode 路径经 XML 实体往返后原值解出。
	got, err := parseWindowsTaskConfigPath(def)
	if err != nil || got != spec.ConfigPath {
		t.Fatalf("locate got=%q err=%v, want %q", got, err, spec.ConfigPath)
	}
}

// windows 任务模式下节点自行打开这两个字面量路径（cmd /c 重定向已移除）；
// cmd/aru 的消费者经导出的 NodeLogPaths 取值，本测试锁死字面量形状。
func TestNodeLogPathsWindowsLiterals(t *testing.T) {
	out, errLog := NodeLogPaths("windows", `C:\data\aru node`)
	if out != `C:\data\aru node\logs\node.out.log` || errLog != `C:\data\aru node\logs\node.err.log` {
		t.Fatalf("NodeLogPaths(windows) = %q, %q", out, errLog)
	}
}

func TestGoldenSystemdUnit(t *testing.T) {
	def, err := SystemdUnit(goldenLinuxSpec)
	if err != nil {
		t.Fatal(err)
	}
	want := `[Unit]
Description=aru device node

[Service]
ExecStart="/usr/local/bin/aru" node run --config "/home/alice/.local/share/aru/node/node.json"
Restart=always
RestartSec=5
StandardOutput=append:/home/alice/.local/share/aru/node/logs/node.out.log
StandardError=append:/home/alice/.local/share/aru/node/logs/node.err.log

[Install]
WantedBy=default.target
`
	if string(def) != want {
		t.Fatalf("unit mismatch:\n got:\n%s\nwant:\n%s", def, want)
	}
	assertNoSecretsInDefinition(t, def)
}

// LogonTrigger 的 UserId 与其余值一样过 xmlEscape；改坏为直接拼接时，
// User 含 XML 特殊字符的输出与转义期望不符，本测试变红。
func TestWindowsTaskXMLEscapesLogonUser(t *testing.T) {
	spec := goldenWindowsSpec
	spec.User = `ARU<&est\alice`
	def, err := WindowsTaskXML(spec)
	if err != nil {
		t.Fatal(err)
	}
	if got := decodeUTF16LE(t, def); !strings.Contains(got, `<UserId>ARU&lt;&amp;est\alice</UserId>`) {
		t.Fatalf("logon user not XML-escaped:\n%s", got)
	}
}

// User 为空的 spec 拒绝生成：不带 UserId 的 LogonTrigger 是「任何用户」
// 触发器（#249）。改回允许空 User 时本测试变红。
func TestWindowsTaskXMLRequiresUser(t *testing.T) {
	spec := goldenWindowsSpec
	spec.User = ""
	if _, err := WindowsTaskXML(spec); err == nil || !strings.Contains(err.Error(), "logon user") {
		t.Fatalf("err = %v, want non-empty logon-user error", err)
	}
}

// 相对路径与非空校验：三个生成器共用 validateSpec，抽一个生成器验证。
func TestServiceSpecValidation(t *testing.T) {
	rel := ServiceSpec{ArUPath: "aru", ConfigPath: "/x/node.json", DataDir: "/x"}
	if _, err := LaunchAgentPlist(rel); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Fatalf("err = %v, want relative-path error", err)
	}
	empty := ServiceSpec{ArUPath: "/aru", ConfigPath: "", DataDir: "/x"}
	if _, err := SystemdUnit(empty); err == nil || !strings.Contains(err.Error(), "non-empty") {
		t.Fatalf("err = %v, want non-empty error", err)
	}
}
