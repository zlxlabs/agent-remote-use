package node

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf16"
)

// service_locate_test.go：InstalledNodeConfigPath 的三平台表驱动用例。所有
// 定义字节都由 service.go 生成器产出（producer 即生成器）；错误用例只对生成
// 字节做「摘掉被测元素」的手术式修改，不手写形状。windows 的生成器校验要求
// 盘符绝对路径，Linux 测试宿主上无法让该路径真实存在，故 windows 的完整
// happy path 分两层：解析层直取完整路径，集成层断言解析值进入可读性检查。

type locateFakeRunner struct {
	argv [][]string
	out  []byte
	err  error
	// tasks 按任务名分流应答（legacy 探测与派生名查询任务名不同）；nil/缺省
	// 用 out/err 统一应答。
	tasks  map[string][]byte
	errors map[string]error
}

func (r *locateFakeRunner) Run(name string, args ...string) ([]byte, error) {
	r.argv = append(r.argv, append([]string{name}, args...))
	if r.tasks != nil && len(args) >= 3 && args[0] == "/Query" {
		if len(args) != 5 || args[3] != "/XML" || args[4] != "/HRESULT" {
			return nil, fmt.Errorf("unexpected schtasks query argv %v; want /Query /TN <task> /XML /HRESULT", args)
		}
		if err, ok := r.errors[args[2]]; ok {
			return nil, err
		}
		if def, ok := r.tasks[args[2]]; ok && def != nil {
			return def, nil
		}
		return nil, taskQueryExitError(args[2], 0x80070003, fmt.Sprintf("ERROR: task %s does not exist", args[2]))
	}
	return r.out, r.err
}

// locateSpec 造一个带空格的数据目录（与 golden 布局同源）并在 ConfigPath
// 放占位文件，返回 spec 与文件路径；darwin/linux 用例的 ConfigPath 真实
// 存在，windows 用例只用于生成字节。
func locateSpec(t *testing.T) (ServiceSpec, string) {
	t.Helper()
	base := t.TempDir()
	dataDir := filepath.Join(base, "aru node data")
	cfgPath := filepath.Join(dataDir, NodeConfigFilename)
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	spec := ServiceSpec{
		ArUPath:    "/usr/local/bin/aru",
		ConfigPath: cfgPath,
		DataDir:    dataDir,
		User:       `ARUNET\alice`,
	}
	return spec, cfgPath
}

// writeInstalledDefinition 把生成器字节写到 locator 将要读取的真实布局位置，
// 返回定义路径。
func writeInstalledDefinition(t *testing.T, goos, home string, def []byte) string {
	t.Helper()
	var path string
	switch goos {
	case "darwin":
		path = filepath.Join(home, "Library", "LaunchAgents", nodeServiceLabel+".plist")
	case "linux":
		path = filepath.Join(home, ".config", "systemd", "user", nodeServiceName+".service")
	default:
		t.Fatalf("no on-disk layout for %s", goos)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, def, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestInstalledNodeConfigPathPerPlatform(t *testing.T) {
	t.Run("darwin plist", func(t *testing.T) {
		spec, wantPath := locateSpec(t)
		def, err := LaunchAgentPlist(spec)
		if err != nil {
			t.Fatal(err)
		}
		home := t.TempDir()
		writeInstalledDefinition(t, "darwin", home, def)
		got, err := InstalledNodeConfigPath(ServiceLocator{Goos: "darwin", HomeDir: home})
		if err != nil || got != wantPath {
			t.Fatalf("got=%q err=%v, want %q", got, err, wantPath)
		}
	})
	t.Run("linux unit", func(t *testing.T) {
		spec, wantPath := locateSpec(t)
		def, err := SystemdUnit(spec)
		if err != nil {
			t.Fatal(err)
		}
		home := t.TempDir()
		writeInstalledDefinition(t, "linux", home, def)
		got, err := InstalledNodeConfigPath(ServiceLocator{Goos: "linux", HomeDir: home})
		if err != nil || got != wantPath {
			t.Fatalf("got=%q err=%v, want %q", got, err, wantPath)
		}
	})
	t.Run("windows task query", func(t *testing.T) {
		// 生成器按 windows 语义校验（盘符路径），golden spec 即真实形状；
		// 该路径在 Linux 测试宿主上不存在，集成层借「可读性检查」的错误
		// 文本证明解析出的正是生成器写入的路径。
		def, err := WindowsTaskXML(goldenWindowsSpec)
		if err != nil {
			t.Fatal(err)
		}
		wantPath := goldenWindowsSpec.ConfigPath
		// 解析层：生成器字节（UTF-16LE+BOM）解出 --config 完整值。
		got, err := parseWindowsTaskConfigPath(def)
		if err != nil || got != wantPath {
			t.Fatalf("parse got=%q err=%v, want %q", got, err, wantPath)
		}
		// 集成层：schtasks /Query /XML 的 argv 断言 + 解析值进入可读性检查
		// （Linux 宿主上盘符路径不存在，错误必须带出解析出的配置路径与任务
		// 标识，证明前两步都走通）。
		runner := &locateFakeRunner{tasks: map[string][]byte{goldenWindowsTaskName: def}}
		_, err = InstalledNodeConfigPath(ServiceLocator{Goos: "windows", Runner: runner, WindowsConfigPath: wantPath})
		if err == nil ||
			!strings.Contains(err.Error(), wantPath) ||
			!strings.Contains(err.Error(), "scheduled task "+goldenWindowsTaskName) {
			t.Fatalf("err=%v, want unreadable-config error naming task and parsed path %q", err, wantPath)
		}
		// 两次查询：先 legacy 固定名（不在册），再派生名（在册并返回定义）。
		want := [][]string{
			{"schtasks", "/Query", "/TN", nodeServiceName, "/XML", "/HRESULT"},
			{"schtasks", "/Query", "/TN", goldenWindowsTaskName, "/XML", "/HRESULT"},
		}
		if len(runner.argv) != len(want) {
			t.Fatalf("argv=%v, want %v", runner.argv, want)
		}
		for i := range want {
			if strings.Join(runner.argv[i], " ") != strings.Join(want[i], " ") {
				t.Fatalf("argv=%v, want %v", runner.argv, want)
			}
		}
	})
	t.Run("windows task query accepts plain utf8", func(t *testing.T) {
		def, err := WindowsTaskXML(goldenWindowsSpec)
		if err != nil {
			t.Fatal(err)
		}
		text, err := decodeWindowsTaskXMLText(def)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := parseWindowsTaskConfigPath(text); err != nil {
			t.Fatalf("utf-8 variant of generator bytes must parse: %v", err)
		}
	})
}

func TestInstalledNodeConfigPathRejectsDerivedIdentityMismatch(t *testing.T) {
	foreign := ServiceSpec{
		ArUPath:    `C:\Program Files\aru\aru.exe`,
		ConfigPath: `C:\Users\alice\AppData\Local\aru\other-node\node.json`,
		DataDir:    `C:\Users\alice\AppData\Local\aru\other-node`, User: `ARUNET\alice`,
	}
	definition, err := WindowsTaskXML(foreign)
	if err != nil {
		t.Fatal(err)
	}
	runner := &locateFakeRunner{tasks: map[string][]byte{goldenWindowsTaskName: definition}}
	_, err = InstalledNodeConfigPath(ServiceLocator{
		Goos: "windows", Runner: runner, WindowsConfigPath: goldenWindowsSpec.ConfigPath,
	})
	if err == nil || errors.Is(err, ErrNodeServiceNotFound) || !strings.Contains(err.Error(), "different derived task identity") {
		t.Fatalf("locator err=%v, want fail-loud derived-identity mismatch", err)
	}
}

// Windows 归属解析只接受生成器唯一启动动作与唯一 config flag。每个反例都从
// 真实 producer XML 字节做单点变异，拒绝歧义动作且只执行只读 Query。
func TestVerifyWindowsTaskOwnershipRejectsAmbiguousActions(t *testing.T) {
	generated, err := WindowsTaskXML(goldenWindowsSpec)
	if err != nil {
		t.Fatal(err)
	}
	text, err := decodeWindowsTaskXMLText(generated)
	if err != nil {
		t.Fatal(err)
	}
	configValue := goldenWindowsSpec.ConfigPath
	cases := []struct {
		name string
		old  string
		new  string
	}{
		{name: "duplicate config flag", old: "--from-task</Arguments>", new: `--config "C:\foreign\node.json" --from-task</Arguments>`},
		{name: "equals config flag", old: `--config "` + configValue + `"`, new: `--config=` + configValue},
		{name: "single dash config flag", old: `--config "` + configValue + `"`, new: `-config "` + configValue + `"`},
		{name: "extra flag", old: "--from-task</Arguments>", new: "--enable-echo --from-task</Arguments>"},
		{name: "extra Exec action", old: "</Actions>", new: `<Exec><Command>C:\Windows\System32\conhost.exe</Command><Arguments>--headless "C:\Program Files\aru\aru.exe" node run --config "` + configValue + `" --from-task</Arguments></Exec></Actions>`},
		{name: "second Actions element", old: "</Task>", new: `<Actions Context="Author"><Exec><Command>C:\Windows\System32\conhost.exe</Command><Arguments>--headless "C:\Program Files\aru\aru.exe" node run --config "` + configValue + `" --from-task</Arguments></Exec></Actions></Task>`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mutated := strings.Replace(string(text), tc.old, tc.new, 1)
			if mutated == string(text) {
				t.Fatalf("test mutation did not change generated fixture at %q", tc.old)
			}
			runner := &locateFakeRunner{tasks: map[string][]byte{goldenWindowsTaskName: encodeWindowsTaskText(mutated)}}
			if _, err := VerifyWindowsTaskOwnership(runner, goldenWindowsSpec.ConfigPath); err == nil {
				t.Fatal("ambiguous scheduled task action was accepted")
			}
			if len(runner.argv) != 2 || runner.argv[0][1] != "/Query" || runner.argv[1][1] != "/Query" {
				t.Fatalf("ambiguous action caused task side effects: %v", runner.argv)
			}
		})
	}
}

func TestInstalledNodeConfigPathNotFound(t *testing.T) {
	t.Run("darwin no plist", func(t *testing.T) {
		_, err := InstalledNodeConfigPath(ServiceLocator{Goos: "darwin", HomeDir: t.TempDir()})
		if !errors.Is(err, ErrNodeServiceNotFound) {
			t.Fatalf("err=%v, want ErrNodeServiceNotFound", err)
		}
	})
	t.Run("linux no unit", func(t *testing.T) {
		_, err := InstalledNodeConfigPath(ServiceLocator{Goos: "linux", HomeDir: t.TempDir()})
		if !errors.Is(err, ErrNodeServiceNotFound) {
			t.Fatalf("err=%v, want ErrNodeServiceNotFound", err)
		}
	})
	t.Run("windows derived task absent", func(t *testing.T) {
		// 派生名查询返回真实 absent HRESULT → 不在册并回落默认目录。
		runner := &locateFakeRunner{tasks: map[string][]byte{}}
		_, err := InstalledNodeConfigPath(ServiceLocator{Goos: "windows", Runner: runner, WindowsConfigPath: `C:\x\node.json`})
		if !errors.Is(err, ErrNodeServiceNotFound) {
			t.Fatalf("err=%v, want ErrNodeServiceNotFound", err)
		}
	})
	t.Run("windows query failure fails loud", func(t *testing.T) {
		// 查询权限故障返回真实 05，错误文本里仍有任务名；必须 fail loud，不能回落。
		runner := &locateFakeRunner{err: taskQueryExitError(nodeServiceName, 0x80070005, "access denied")}
		_, err := InstalledNodeConfigPath(ServiceLocator{Goos: "windows", Runner: runner})
		if err == nil || errors.Is(err, ErrNodeServiceNotFound) {
			t.Fatalf("err=%v, want loud failure naming the probe, not not-found", err)
		}
	})
	t.Run("windows derived query failure fails loud", func(t *testing.T) {
		failure := taskQueryExitError(goldenWindowsTaskName, 0x80070005, "access denied while reading task "+goldenWindowsTaskName)
		runner := &locateFakeRunner{tasks: map[string][]byte{}, errors: map[string]error{goldenWindowsTaskName: failure}}
		_, err := InstalledNodeConfigPath(ServiceLocator{Goos: "windows", Runner: runner, WindowsConfigPath: goldenWindowsSpec.ConfigPath})
		if err == nil || errors.Is(err, ErrNodeServiceNotFound) || !strings.Contains(err.Error(), "task-query-failed") {
			t.Fatalf("err=%v, want derived task query failure, not absence", err)
		}
	})
	t.Run("windows legacy task fails loud", func(t *testing.T) {
		runner := &locateFakeRunner{tasks: map[string][]byte{nodeServiceName: []byte("<Task></Task>")}}
		_, err := InstalledNodeConfigPath(ServiceLocator{Goos: "windows", Runner: runner, WindowsConfigPath: `C:\x\node.json`})
		if !errors.Is(err, ErrLegacyWindowsNode) {
			t.Fatalf("err=%v, want legacy-node-install-detected", err)
		}
	})
}

// TestInstalledNodeConfigPathFailFast：定义存在但坏的三类失败——解析不出
// --config、指向的文件不存在、指向的路径不可读（目录）——都必须报错且错误
// 文本含定义路径，且不能被误判成 ErrNodeServiceNotFound（否则 doctor 会
// 静默回落默认目录，正是本卡要消灭的行为）。
func TestInstalledNodeConfigPathFailFast(t *testing.T) {
	spec, _ := locateSpec(t)
	cases := []struct {
		name    string
		goos    string
		def     []byte
		defPath func(home string) string
		wantIn  []string
	}{
		{
			name: "darwin plist without --config",
			goos: "darwin",
			def: mustDefinition(t, func() ([]byte, error) {
				raw, err := LaunchAgentPlist(spec)
				if err != nil {
					return nil, err
				}
				mutated := strings.ReplaceAll(string(raw), "\t\t<string>--config</string>\n", "")
				mutated = strings.ReplaceAll(mutated, "\t\t<string>"+spec.ConfigPath+"</string>\n", "")
				return []byte(mutated), nil
			}),
			defPath: func(home string) string {
				return filepath.Join(home, "Library", "LaunchAgents", nodeServiceLabel+".plist")
			},
			wantIn: []string{"--config"},
		},
		{
			name: "linux unit without --config",
			goos: "linux",
			def: mustDefinition(t, func() ([]byte, error) {
				raw, err := SystemdUnit(spec)
				if err != nil {
					return nil, err
				}
				return []byte(strings.Replace(string(raw), `--config "`+spec.ConfigPath+`"`, "", 1)), nil
			}),
			defPath: func(home string) string {
				return filepath.Join(home, ".config", "systemd", "user", nodeServiceName+".service")
			},
			wantIn: []string{"--config"},
		},
		{
			name: "windows task without --config",
			goos: "windows",
			def: mustDefinition(t, func() ([]byte, error) {
				raw, err := WindowsTaskXML(goldenWindowsSpec)
				if err != nil {
					return nil, err
				}
				// 摘掉 --config 参数后按生成器同款编码（UTF-16LE+BOM）回填。
				text, err := decodeWindowsTaskXMLText(raw)
				if err != nil {
					return nil, err
				}
				mutated := strings.Replace(string(text),
					`--config "`+goldenWindowsSpec.ConfigPath+`"`, "", 1)
				return encodeWindowsTaskText(mutated), nil
			}),
			defPath: func(string) string { return "scheduled task " + nodeServiceName },
			wantIn:  []string{"--config"},
		},
		{
			name: "darwin points to missing config",
			goos: "darwin",
			def: mustDefinition(t, func() ([]byte, error) {
				missing := spec
				missing.ConfigPath = filepath.Join(t.TempDir(), "gone", NodeConfigFilename)
				return LaunchAgentPlist(missing)
			}),
			defPath: func(home string) string {
				return filepath.Join(home, "Library", "LaunchAgents", nodeServiceLabel+".plist")
			},
			wantIn: []string{NodeConfigFilename, "unreadable"},
		},
		{
			name: "linux points to a directory",
			goos: "linux",
			def: mustDefinition(t, func() ([]byte, error) {
				dirAsCfg := t.TempDir()
				// 目录不可读（EISDIR），任何 uid 下都成立，root 容器也不例外。
				unit := spec
				unit.ConfigPath = dirAsCfg
				return SystemdUnit(unit)
			}),
			defPath: func(home string) string {
				return filepath.Join(home, ".config", "systemd", "user", nodeServiceName+".service")
			},
			wantIn: []string{"is a directory", "unreadable"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got string
			var err error
			switch tc.goos {
			case "windows":
				_, err = InstalledNodeConfigPath(ServiceLocator{Goos: tc.goos,
					Runner: &locateFakeRunner{tasks: map[string][]byte{
						goldenWindowsTaskName: tc.def,
					}},
					WindowsConfigPath: goldenWindowsSpec.ConfigPath})
			default:
				home := t.TempDir()
				writeInstalledDefinition(t, tc.goos, home, tc.def)
				got = tc.defPath(home)
				_, err = InstalledNodeConfigPath(ServiceLocator{Goos: tc.goos, HomeDir: home})
			}
			if err == nil {
				t.Fatal("want fail fast error, got nil")
			}
			if errors.Is(err, ErrNodeServiceNotFound) {
				t.Fatalf("err=%v must not be ErrNodeServiceNotFound (doctor would fall back silently)", err)
			}
			if got != "" && !strings.Contains(err.Error(), got) {
				t.Fatalf("err=%q, want definition path %q", err, got)
			}
			for _, want := range tc.wantIn {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("err=%q, want contains %q", err, want)
				}
			}
		})
	}
}

func mustDefinition(t *testing.T, gen func() ([]byte, error)) []byte {
	t.Helper()
	def, err := gen()
	if err != nil {
		t.Fatal(err)
	}
	return def
}

// encodeWindowsTaskText 是 decodeWindowsTaskXMLText 的逆操作：UTF-16LE+BOM，
// 与 WindowsTaskXML 的写出形状一致（手术式修改生成字节后回填用）。
func encodeWindowsTaskText(text string) []byte {
	units := utf16.Encode([]rune(text))
	def := make([]byte, 2+2*len(units))
	def[0], def[1] = 0xff, 0xfe
	for i, unit := range units {
		binary.LittleEndian.PutUint16(def[2+2*i:], unit)
	}
	return def
}

// 基线录制的旧 cmd /c 动作字节保留为反例；派生归属解析只能接受当前生成器
// 的单层 Exec 形状，旧动作不得被当成当前安装授权。
func TestWindowsTaskLegacyFixtureRejectedForDerivedOwnership(t *testing.T) {
	def, err := os.ReadFile(filepath.Join("testdata", "windows-task-xml-cmd-redir-utf16le.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseWindowsTaskConfigPath(def); err == nil {
		t.Fatal("legacy cmd /c task action was accepted as a current owned task")
	}
}

func TestWindowsTaskXMLByteEncoding(t *testing.T) {
	t.Run("real schtasks fixture is recognized as the legacy task", func(t *testing.T) {
		// 真机录制的 schtasks /Query /XML 输出（旧 cmd /c 形状）在固定名下
		// 出现 → legacy fail loud（PR1 不迁移）；fixture 仍锁定旧系统任务的真实 XML。
		fixture, err := os.ReadFile(filepath.Join("testdata", "schtasks-query-xml-ascii-utf16decl.bin"))
		if err != nil {
			t.Fatal(err)
		}
		runner := &locateFakeRunner{tasks: map[string][]byte{nodeServiceName: fixture}}
		_, err = InstalledNodeConfigPath(ServiceLocator{Goos: "windows", Runner: runner, WindowsConfigPath: goldenWindowsSpec.ConfigPath})
		if !errors.Is(err, ErrLegacyWindowsNode) {
			t.Fatalf("err=%v, want legacy-node-install-detected", err)
		}
		if len(runner.argv) != 1 || runner.argv[0][3] != nodeServiceName {
			t.Fatalf("argv=%v, want only the legacy probe", runner.argv)
		}
	})

	t.Run("join task with UTF-16 declaration in ASCII bytes and real line ending", func(t *testing.T) {
		generated, err := WindowsTaskXML(goldenWindowsSpec)
		if err != nil {
			t.Fatal(err)
		}
		text, err := decodeWindowsTaskXMLText(generated)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(text), "encoding=\"UTF-16\"?>\n") {
			t.Fatal("generated join task has no UTF-16 declaration followed by LF")
		}
		asciiXML := strings.Replace(string(text), "?>\n", "?>\r\r\n", 1)
		for i, b := range []byte(asciiXML) {
			if b > 0x7f {
				t.Fatalf("join XML byte %d is not ASCII: 0x%02x", i, b)
			}
		}
		got, err := parseWindowsTaskConfigPath([]byte(asciiXML))
		if err != nil || got != goldenWindowsSpec.ConfigPath {
			t.Fatalf("parse got=%q err=%v, want absolute config path %q", got, err, goldenWindowsSpec.ConfigPath)
		}
	})

	t.Run("UTF-16LE BOM remains supported", func(t *testing.T) {
		generated, err := WindowsTaskXML(goldenWindowsSpec)
		if err != nil {
			t.Fatal(err)
		}
		got, err := parseWindowsTaskConfigPath(generated)
		if err != nil || got != goldenWindowsSpec.ConfigPath {
			t.Fatalf("parse got=%q err=%v, want %q", got, err, goldenWindowsSpec.ConfigPath)
		}
	})

	t.Run("UTF-8 BOM is stripped", func(t *testing.T) {
		generated, err := WindowsTaskXML(goldenWindowsSpec)
		if err != nil {
			t.Fatal(err)
		}
		text, err := decodeWindowsTaskXMLText(generated)
		if err != nil {
			t.Fatal(err)
		}
		input := append([]byte{0xef, 0xbb, 0xbf}, text...)
		got, err := parseWindowsTaskConfigPath(input)
		if err != nil || got != goldenWindowsSpec.ConfigPath {
			t.Fatalf("parse got=%q err=%v, want %q", got, err, goldenWindowsSpec.ConfigPath)
		}
	})

	t.Run("invalid UTF-8 fails with config hint", func(t *testing.T) {
		runner := &locateFakeRunner{tasks: map[string][]byte{goldenWindowsTaskName: []byte("<Task>\xff</Task>")}}
		_, err := InstalledNodeConfigPath(ServiceLocator{Goos: "windows", Runner: runner, WindowsConfigPath: goldenWindowsSpec.ConfigPath})
		if err == nil || !strings.Contains(err.Error(), "计划任务 XML 编码无法识别") ||
			!strings.Contains(err.Error(), "aru doctor --config <node.json>") {
			t.Fatalf("err=%v, want unknown-encoding error with doctor --config hint", err)
		}
	})
}
