package node

import (
	"encoding/binary"
	"strings"
	"testing"
	"unicode/utf16"
)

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
// stdout/stderr 路径都在数据目录内；不含令牌、网关地址、pin。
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

func TestGoldenWindowsTaskXML(t *testing.T) {
	def, err := WindowsTaskXML(goldenWindowsSpec)
	if err != nil {
		t.Fatal(err)
	}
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
	got := string(utf16.Decode(units))
	want := `<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo>
    <Description>aru device node (installed by aru join)</Description>
  </RegistrationInfo>
  <Triggers>
    <LogonTrigger>
      <Enabled>true</Enabled>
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
      <Command>cmd.exe</Command>
      <Arguments>/c ""C:\Program Files\aru\aru.exe" node run --config "C:\Users\alice\AppData\Local\aru\node\node.json" 1&gt;&gt;"C:\Users\alice\AppData\Local\aru\node\logs\node.out.log" 2&gt;&gt;"C:\Users\alice\AppData\Local\aru\node\logs\node.err.log""</Arguments>
    </Exec>
  </Actions>
</Task>
`
	if got != want {
		t.Fatalf("task xml mismatch:\n got:\n%s\nwant:\n%s", got, want)
	}
	assertNoSecretsInDefinition(t, []byte(got))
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
