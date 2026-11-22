package node

// windows 安装与停旧原语的测试：argv 与真实 producer 字节断言都集中在这
// 里（对应编排位于 service_install_windows.go / service_install.go；golden
// 与派生名向量在 service_test.go）。文件名用 _win_ 而非 _windows_：后者是
// GOOS 构建后缀，会让本文件在 Linux CI 上不编译——这些跨边界断言必须在
// CI 运行（#303）。failingAtRunner 等 fake 由 service_install_test.go /
// service_restart_test.go 共用，不在此文件。

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type windowsXMLRunner struct {
	recordingRunner
	failCreates int
	xmlPayloads [][]byte
	// tasks 模拟系统侧任务在册表：任务名 → 定义 XML；nil/缺省 = 不在册。
	// /Create 读入临时文件真实字节并注册（真实 producer 字节贯穿全链），
	// /Delete 注销；/End 无操作（假上游只反快 argv，任务状态由测试断言）。
	tasks map[string][]byte
}

func (r *windowsXMLRunner) Run(name string, args ...string) ([]byte, error) {
	if name == "schtasks" && len(args) >= 3 && args[0] == "/Query" && args[1] == "/TN" {
		out, _ := r.recordingRunner.Run(name, args...)
		if def, ok := r.tasks[args[2]]; ok && def != nil {
			return def, nil
		}
		return out, taskQueryExitError(args[2], 0x80070002, fmt.Sprintf("ERROR: task %s does not exist", args[2]))
	}
	if name == "schtasks" && len(args) >= 2 && args[0] == "/Create" {
		out, _ := r.recordingRunner.Run(name, args...)
		payload, readErr := os.ReadFile(args[len(args)-1])
		if readErr != nil {
			return out, readErr
		}
		r.xmlPayloads = append(r.xmlPayloads, payload)
		if r.failCreates > 0 {
			r.failCreates--
			return nil, errors.New("schtasks: fake create failure")
		}
		for i, a := range args {
			if a == "/TN" && i+1 < len(args) {
				if r.tasks == nil {
					r.tasks = map[string][]byte{}
				}
				r.tasks[args[i+1]] = payload
			}
		}
		return out, nil
	}
	if name == "schtasks" && len(args) >= 4 && args[0] == "/Delete" {
		out, _ := r.recordingRunner.Run(name, args...)
		for i, a := range args {
			if a == "/TN" && i+1 < len(args) && r.tasks != nil {
				delete(r.tasks, args[i+1])
			}
		}
		return out, nil
	}
	return r.recordingRunner.Run(name, args...)
}

// windows 首装与替换流程：先 legacy 固定名探测与派生任务归属核验（两次
// /Query），再 /Create（首装无 /F——不得覆盖任何同名任务；替换经核验才
// /F 覆盖自己的任务）、/Run；无 /End——停旧与退出证明是 join 停旧原语
// （StopWindowsNodeForJoin）的责任，install 只发布定义并启动。任务 XML 的
// 宿主落点在数据目录下（派生名副本）；内容里的 windows 路径形状由 golden
// 锁。改坏流程顺序（漏 Query、首装带 /F、End 复活）本测试变红。
func TestInstallWindowsCreateThenRun(t *testing.T) {
	for _, tc := range []struct {
		name       string
		registered bool
		wantStatus string
	}{
		{"fresh", false, ServiceInstalled},
		{"replace", true, ServiceReplaced},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec, dir := hostSpec(t, `C:\Program Files\aru\aru.exe`, `C:\Users\alice\AppData\Local\aru\node\node.json`)
			runner := &windowsXMLRunner{}
			if tc.registered {
				oldDef, err := WindowsTaskXML(spec)
				if err != nil {
					t.Fatal(err)
				}
				runner.tasks = map[string][]byte{goldenWindowsTaskName: oldDef}
				// 数据目录副本已存在且内容陈旧（上一轮 join 的旧定义）：替换
				// 状态的判据——内容相同会走 unchanged 直接 /Run。
				if err := os.WriteFile(filepath.Join(dir, goldenWindowsTaskName+".task.xml"), []byte("<old definition bytes/>\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			res, err := InstallNodeService(ServiceInstallOptions{
				ArUPath: spec.ArUPath, ConfigPath: spec.ConfigPath,
				DataDir: dir, Goos: "windows", Runner: runner, User: spec.User,
			})
			if err != nil {
				t.Fatal(err)
			}
			xmlPath := filepath.Join(dir, goldenWindowsTaskName+".task.xml")
			if res.DefinitionPath != xmlPath || res.Status != tc.wantStatus {
				t.Fatalf("res = %+v, want path %s status %s", res, xmlPath, tc.wantStatus)
			}
			calls := runner.recorded()
			if len(calls) != 4 || calls[0][1] != "/Query" || calls[1][1] != "/Query" || calls[2][1] != "/Create" || calls[3][1] != "/Run" {
				t.Fatalf("calls = %v, want Query legacy, Query derived, Create, Run", calls)
			}
			if calls[0][3] != nodeServiceName || calls[1][3] != goldenWindowsTaskName {
				t.Fatalf("query targets = %v / %v, want legacy then derived", calls[0][3], calls[1][3])
			}
			tempPath := calls[2][len(calls[2])-1]
			if tempPath == xmlPath {
				t.Fatalf("schtasks /XML path = target %q, want temporary file", tempPath)
			}
			wantCreate := []string{"schtasks", "/Create"}
			if tc.registered {
				wantCreate = append(wantCreate, "/F")
			}
			wantCreate = append(wantCreate, "/TN", goldenWindowsTaskName, "/XML", tempPath)
			assertCalls(t, &runner.recordingRunner, [][]string{
				{"schtasks", "/Query", "/TN", nodeServiceName, "/XML", "/HRESULT"},
				{"schtasks", "/Query", "/TN", goldenWindowsTaskName, "/XML", "/HRESULT"},
				wantCreate,
				{"schtasks", "/Run", "/TN", goldenWindowsTaskName},
			})
			want, err := WindowsTaskXML(spec)
			if err != nil {
				t.Fatal(err)
			}
			assertFileBytesAndPerm(t, xmlPath, want, 0o600)
			if _, err := os.Stat(filepath.Join(dir, "logs")); err != nil {
				t.Fatalf("logs dir not created: %v", err)
			}
		})
	}
}

// 本地副本与系统任务不同步时，安装状态以系统归属为准：副本相同但系统任务
// absent 仍要首装，不得报告 unchanged 或跳过 /Create。改坏 F8 的系统查询时红。
func TestInstallWindowsMatchingCopyDoesNotHideMissingSystemTask(t *testing.T) {
	spec, dir := hostSpec(t, `C:\Program Files\aru\aru.exe`, `C:\Users\alice\AppData\Local\aru\node\node.json`)
	def, err := WindowsTaskXML(spec)
	if err != nil {
		t.Fatal(err)
	}
	taskName, err := WindowsNodeTaskName(spec.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	copyPath := filepath.Join(dir, taskName+".task.xml")
	if err := os.WriteFile(copyPath, def, 0o600); err != nil {
		t.Fatal(err)
	}
	runner := &windowsXMLRunner{}
	result, err := InstallNodeService(ServiceInstallOptions{
		ArUPath: spec.ArUPath, ConfigPath: spec.ConfigPath, DataDir: dir,
		Goos: "windows", User: spec.User, Runner: runner,
	})
	if err != nil || result.Status != ServiceInstalled {
		t.Fatalf("install result=%+v err=%v, want system-side first install", result, err)
	}
	calls := runner.recorded()
	if len(calls) != 4 || strings.Join(calls[0], " ") != "schtasks /Query /TN aru-node /XML /HRESULT" ||
		strings.Join(calls[1], " ") != "schtasks /Query /TN "+taskName+" /XML /HRESULT" ||
		len(calls[2]) != 6 || strings.Join(calls[2][:5], " ") != "schtasks /Create /TN "+taskName+" /XML" ||
		strings.Join(calls[3], " ") != "schtasks /Run /TN "+taskName {
		t.Fatalf("install argv=%v, want two HRESULT queries, non-forced Create and Run", calls)
	}
	if filepath.Dir(calls[2][5]) != dir || !strings.HasPrefix(filepath.Base(calls[2][5]), taskName+".task-") ||
		filepath.Base(calls[2][5]) == filepath.Base(copyPath) {
		t.Fatalf("schtasks /Create XML argument=%q, want a temporary producer file under %q", calls[2][5], dir)
	}
}

// 本地副本一致不能掩盖系统启动动作漂移：同 config 下 ArUPath 或 Command 变化
// 都必须以 /Create /F 收敛，不能 /Run 后报告 unchanged。
func TestInstallWindowsUnchangedChecksSystemActionSemantics(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(ServiceSpec) ServiceSpec
	}{
		{name: "different aru path", mutate: func(spec ServiceSpec) ServiceSpec {
			spec.ArUPath = `C:\other\aru.exe`
			return spec
		}},
		{name: "different command directory", mutate: func(spec ServiceSpec) ServiceSpec {
			spec.SystemDir = `C:\Windows\SysWOW64`
			return spec
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec, dir := hostSpec(t, `C:\Program Files\aru\aru.exe`, `C:\Users\alice\AppData\Local\aru\node\node.json`)
			wanted, err := WindowsTaskXML(spec)
			if err != nil {
				t.Fatal(err)
			}
			taskName, err := WindowsNodeTaskName(spec.ConfigPath)
			if err != nil {
				t.Fatal(err)
			}
			copyPath := filepath.Join(dir, taskName+".task.xml")
			if err := os.WriteFile(copyPath, wanted, 0o600); err != nil {
				t.Fatal(err)
			}
			registered, err := WindowsTaskXML(tc.mutate(spec))
			if err != nil {
				t.Fatal(err)
			}
			runner := &windowsXMLRunner{tasks: map[string][]byte{taskName: registered}}
			result, err := InstallNodeService(ServiceInstallOptions{
				ArUPath: spec.ArUPath, ConfigPath: spec.ConfigPath, DataDir: dir,
				Goos: "windows", User: spec.User, Runner: runner,
			})
			if err != nil || result.Status != ServiceReplaced {
				t.Fatalf("result=%+v err=%v, want replacement of drifted system action", result, err)
			}
			calls := runner.recorded()
			if len(calls) != 4 || calls[2][1] != "/Create" || calls[2][2] != "/F" || calls[3][1] != "/Run" {
				t.Fatalf("system action drift was not repaired with /Create /F and /Run: %v", calls)
			}
		})
	}
}

// `unchanged` 只能在系统动作的 Command、ArUPath、ConfigPath 与期望启动语义一致
// 时返回；本地副本同字节不能掩盖注册侧动作漂移。
func TestInstallWindowsUnchangedChecksSystemActionSemantics(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(ServiceSpec) ServiceSpec
	}{
		{name: "different aru path", mutate: func(spec ServiceSpec) ServiceSpec {
			spec.ArUPath = `C:\other\aru.exe`
			return spec
		}},
		{name: "different command directory", mutate: func(spec ServiceSpec) ServiceSpec {
			spec.SystemDir = `C:\Windows\SysWOW64`
			return spec
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec, dir := hostSpec(t, `C:\Program Files\aru\aru.exe`, `C:\Users\alice\AppData\Local\aru\node\node.json`)
			wanted, err := WindowsTaskXML(spec)
			if err != nil {
				t.Fatal(err)
			}
			taskName, err := WindowsNodeTaskName(spec.ConfigPath)
			if err != nil {
				t.Fatal(err)
			}
			copyPath := filepath.Join(dir, taskName+".task.xml")
			if err := os.WriteFile(copyPath, wanted, 0o600); err != nil {
				t.Fatal(err)
			}
			registered, err := WindowsTaskXML(tc.mutate(spec))
			if err != nil {
				t.Fatal(err)
			}
			runner := &windowsXMLRunner{tasks: map[string][]byte{taskName: registered}}
			result, err := InstallNodeService(ServiceInstallOptions{
				ArUPath: spec.ArUPath, ConfigPath: spec.ConfigPath, DataDir: dir,
				Goos: "windows", User: spec.User, Runner: runner,
			})
			if err != nil || result.Status != ServiceReplaced {
				t.Fatalf("result=%+v err=%v, want replacement of drifted system action", result, err)
			}
			calls := runner.recorded()
			if len(calls) != 4 || calls[2][1] != "/Create" || calls[2][2] != "/F" ||
				calls[3][1] != "/Run" {
				t.Fatalf("system action drift was not repaired with /Create /F and /Run: %v", calls)
			}
		})
	}
}

// 旧派生名副本在任务/本地文件副作用前必须被识别，并给出副本与记录的
// config 路径。改坏别名扫描或 XML 记录解析时本测试变红。
func TestCheckWindowsTaskDefinitionAliasesReportsRecordedConfig(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "node[1]")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(parent, "node1"), 0o700); err != nil {
		t.Fatal(err)
	}
	configPath := `C:\Users\alice\AppData\Local\aru\node\node.json`
	foreignConfig := `C:\Users\alice\AppData\Local\aru\old-node\node.json`
	foreignName, err := WindowsNodeTaskName(foreignConfig)
	if err != nil {
		t.Fatal(err)
	}
	definition, err := WindowsTaskXML(ServiceSpec{
		ArUPath: `C:\Program Files\aru\aru.exe`, ConfigPath: foreignConfig,
		DataDir: `C:\Users\alice\AppData\Local\aru\old-node`, User: `ARUNET\alice`,
	})
	if err != nil {
		t.Fatal(err)
	}
	aliasPath := filepath.Join(dir, foreignName+".task.xml")
	if err := os.WriteFile(aliasPath, definition, 0o600); err != nil {
		t.Fatal(err)
	}
	err = CheckWindowsTaskDefinitionAliases(dir, configPath)
	if err == nil || !strings.Contains(err.Error(), aliasPath) || !strings.Contains(err.Error(), foreignConfig) {
		t.Fatalf("alias check err=%v, want file %q and recorded config %q", err, aliasPath, foreignConfig)
	}
	notDirectory := filepath.Join(parent, "not-a-directory")
	if err := os.WriteFile(notDirectory, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CheckWindowsTaskDefinitionAliases(notDirectory, configPath); err == nil {
		t.Fatal("alias scan ignored a data-directory read error")
	}
}

// windows 他安装占用与旧版固定名任务：任一命中都 fail loud 且零副作用
// （只有 /Query，无 /Create /Run）。改坏归属核验（不比对 config）或吞错，
// 本测试变红。
func TestInstallWindowsRejectsForeignAndLegacyTasks(t *testing.T) {
	spec, dir := hostSpec(t, `C:\Program Files\aru\aru.exe`, `C:\Users\alice\AppData\Local\aru\node\node.json`)
	foreignDef, err := WindowsTaskXML(ServiceSpec{ArUPath: `C:\other\aru.exe`, ConfigPath: `C:\other\install\node.json`, DataDir: `C:\other\install`, User: spec.User})
	if err != nil {
		t.Fatal(err)
	}
	t.Run("foreign task", func(t *testing.T) {
		runner := &windowsXMLRunner{}
		runner.tasks = map[string][]byte{goldenWindowsTaskName: foreignDef}
		_, err = InstallNodeService(ServiceInstallOptions{
			ArUPath: spec.ArUPath, ConfigPath: spec.ConfigPath,
			DataDir: dir, Goos: "windows", Runner: runner, User: spec.User,
		})
		if err == nil || !strings.Contains(err.Error(), "another install") {
			t.Fatalf("err = %v, want foreign-install refusal", err)
		}
		assertQueryOnly(t, runner)
	})
	t.Run("unchanged local copy does not bypass foreign system ownership", func(t *testing.T) {
		wantDef, err := WindowsTaskXML(spec)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, goldenWindowsTaskName+".task.xml"), wantDef, 0o600); err != nil {
			t.Fatal(err)
		}
		runner := &windowsXMLRunner{tasks: map[string][]byte{goldenWindowsTaskName: foreignDef}}
		_, err = InstallNodeService(ServiceInstallOptions{
			ArUPath: spec.ArUPath, ConfigPath: spec.ConfigPath,
			DataDir: dir, Goos: "windows", Runner: runner, User: spec.User,
		})
		if err == nil || !strings.Contains(err.Error(), "another install") {
			t.Fatalf("err=%v, want foreign system ownership rejection despite identical local copy", err)
		}
		assertQueryOnly(t, runner)
	})
	t.Run("legacy task", func(t *testing.T) {
		runner := &windowsXMLRunner{}
		runner.tasks = map[string][]byte{nodeServiceName: []byte("<Task></Task>\n")}
		_, err := InstallNodeService(ServiceInstallOptions{
			ArUPath: spec.ArUPath, ConfigPath: spec.ConfigPath,
			DataDir: dir, Goos: "windows", Runner: runner, User: spec.User,
		})
		if !errors.Is(err, ErrLegacyWindowsNode) {
			t.Fatalf("err = %v, want legacy-node-install-detected", err)
		}
		assertQueryOnly(t, runner)
	})
}

// assertQueryOnly 断言 runner 只收到过 /Query：fail loud 守卫的零副作用
// 判据（任何 /Create /End /Run /Delete 都是副作用泄漏）。
func assertQueryOnly(t *testing.T, runner *windowsXMLRunner) {
	t.Helper()
	for _, c := range runner.recorded() {
		if c[1] != "/Query" {
			t.Fatalf("side effect after guard tripped: %v", c)
		}
	}
}

// schtasks Create 失败时不发布新定义：目标路径保持原样，临时文件清理；
// 再次安装必须再次调用 Create，且 fake runner 在调用时读取到的文件内容是
// 真实 UTF-16LE+BOM producer 字节。改回先写目标文件再调用命令会跳过重试，
// 改坏临时文件编码或调用路径会让 payload 判据变红。
func TestInstallWindowsCreateFailureKeepsDefinitionAndRetries(t *testing.T) {
	for _, registered := range []bool{false, true} {
		name := "fresh"
		if registered {
			name = "replace"
		}
		t.Run(name, func(t *testing.T) {
			spec, dir := hostSpec(t, `C:\Program Files\aru\aru.exe`, `C:\Users\alice\AppData\Local\aru\node\node.json`)
			xmlPath := filepath.Join(dir, goldenWindowsTaskName+".task.xml")
			oldDef := []byte("<old task definition>\n")
			if registered {
				if err := os.WriteFile(xmlPath, oldDef, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			wantDef, err := WindowsTaskXML(spec)
			if err != nil {
				t.Fatal(err)
			}
			runner := &windowsXMLRunner{failCreates: 1}
			if registered {
				runner.tasks = map[string][]byte{goldenWindowsTaskName: wantDef}
			}
			opts := ServiceInstallOptions{
				ArUPath: spec.ArUPath, ConfigPath: spec.ConfigPath,
				DataDir: dir, Goos: "windows", Runner: runner, User: spec.User,
			}
			if _, err := InstallNodeService(opts); err == nil || !strings.Contains(err.Error(), "create scheduled task") {
				t.Fatalf("first install err = %v, want create-task failure", err)
			}
			firstCalls := runner.recorded()
			if len(firstCalls) != 3 || firstCalls[2][1] != "/Create" {
				t.Fatalf("first install calls = %v, want Query legacy, Query derived, Create", firstCalls)
			}
			firstTempPath := firstCalls[2][len(firstCalls[2])-1]
			_ = firstTempPath
			if firstTempPath == xmlPath {
				t.Fatalf("schtasks /XML path = target %q, want temporary file", firstTempPath)
			}
			if len(runner.xmlPayloads) != 1 {
				t.Fatalf("first /XML payload count = %d, want 1", len(runner.xmlPayloads))
			}
			if !bytes.Equal(runner.xmlPayloads[0], wantDef) {
				t.Fatalf("first /XML payload mismatch: got %d bytes, want producer bytes %d", len(runner.xmlPayloads[0]), len(wantDef))
			}
			if len(runner.xmlPayloads[0]) < 2 || runner.xmlPayloads[0][0] != 0xff || runner.xmlPayloads[0][1] != 0xfe {
				t.Fatalf("first /XML payload lacks UTF-16LE BOM: % x", runner.xmlPayloads[0][:min(len(runner.xmlPayloads[0]), 2)])
			}
			if registered {
				assertFileBytesAndPerm(t, xmlPath, oldDef, 0o600)
			} else if _, err := os.Stat(xmlPath); !os.IsNotExist(err) {
				t.Fatalf("target definition after failed Create: stat err = %v, want not-exist", err)
			}
			temps, err := filepath.Glob(filepath.Join(dir, goldenWindowsTaskName+".task-*.xml"))
			if err != nil {
				t.Fatal(err)
			}
			if len(temps) != 0 {
				t.Fatalf("temporary task definitions after failed Create = %v, want none", temps)
			}

			res, err := InstallNodeService(opts)
			if err != nil {
				t.Fatal(err)
			}
			wantStatus := ServiceInstalled
			if registered {
				wantStatus = ServiceReplaced
			}
			if res.Status != wantStatus || res.DefinitionPath != xmlPath {
				t.Fatalf("retry result = %+v, want %s at %s", res, wantStatus, xmlPath)
			}
			calls := runner.recorded()
			if len(calls) != 7 || calls[5][1] != "/Create" || calls[6][1] != "/Run" {
				t.Fatalf("retry calls = %v, want second round Query, Query, Create, Run", calls)
			}
			if registered != strings.Contains(strings.Join(calls[5], " "), " /F ") {
				t.Fatalf("retry /Create flags = %v, want /F only when task was registered by round one", calls[5])
			}
			secondTempPath := calls[5][len(calls[5])-1]
			if secondTempPath == xmlPath {
				t.Fatalf("retry /XML path = target %q, want temporary file", secondTempPath)
			}
			if len(runner.xmlPayloads) != 2 || !bytes.Equal(runner.xmlPayloads[1], wantDef) {
				t.Fatalf("retry /XML payload mismatch: got %d payloads, want two producer payloads", len(runner.xmlPayloads))
			}
			assertFileBytesAndPerm(t, xmlPath, wantDef, 0o600)
			temps, err = filepath.Glob(filepath.Join(dir, goldenWindowsTaskName+".task-*.xml"))
			if err != nil {
				t.Fatal(err)
			}
			if len(temps) != 0 {
				t.Fatalf("temporary task definitions after successful retry = %v, want none", temps)
			}
		})
	}
}

// windows 安装流程的 User 边界：注入取不到当前账户时 fail-loud 且一个
// schtasks 都不调（#249 完成条件 b）；注入 User 时 schtasks /Create 实际
// 收到的临时文件字节（UTF-16LE 解码后）含 <UserId>（完成条件 c，跨边界
// 断言真 producer 字节）。改坏 User 透传（spec() 或安装入口）或吞掉取
// 用户失败的错误，本测试变红。
func TestInstallWindowsUserPropagation(t *testing.T) {
	spec, dir := hostSpec(t, `C:\Program Files\aru\aru.exe`, `C:\Users\alice\AppData\Local\aru\node\node.json`)
	runner := &windowsXMLRunner{}
	orig := currentUser
	currentUser = func() (string, error) { return "", errors.New("no current account") }
	t.Cleanup(func() { currentUser = orig })
	_, err := InstallNodeService(ServiceInstallOptions{
		ArUPath: spec.ArUPath, ConfigPath: spec.ConfigPath,
		DataDir: dir, Goos: "windows", Runner: runner,
	})
	if err == nil || !strings.Contains(err.Error(), "current account") {
		t.Fatalf("err = %v, want current-account error", err)
	}
	if calls := runner.recorded(); len(calls) != 0 {
		t.Fatalf("calls after user lookup failure = %v, want none", calls)
	}
	res, err := InstallNodeService(ServiceInstallOptions{
		ArUPath: spec.ArUPath, ConfigPath: spec.ConfigPath, User: spec.User,
		DataDir: dir, Goos: "windows", Runner: runner,
	})
	if err != nil || res.Status != ServiceInstalled {
		t.Fatalf("err = %v, res = %+v, want installed", err, res)
	}
	if len(runner.xmlPayloads) != 1 {
		t.Fatalf("/XML payload count = %d, want 1", len(runner.xmlPayloads))
	}
	if got := decodeUTF16LE(t, runner.xmlPayloads[0]); !strings.Contains(got, `<UserId>ARUNET\alice</UserId>`) {
		t.Fatalf("task XML given to schtasks lacks logon user:\n%s", got)
	}
}

// join 停旧原语：固定名旧任务在册 → legacy fail loud；派生任务在册 →
// 归属核验后 /End；限时锁等待必须被调用（退出证明不可跳过），超时
// node-still-running fail loud。改坏任一段或吞错，本测试变红。
func TestStopWindowsNodeForJoinProvesExit(t *testing.T) {
	configPath := `C:\Users\alice\AppData\Local\aru\node\node.json`
	dataDir := t.TempDir()
	t.Run("ends owned task and waits lock", func(t *testing.T) {
		runner := &windowsXMLRunner{}
		def, err := WindowsTaskXML(ServiceSpec{ArUPath: `C:\Program Files\aru\aru.exe`, ConfigPath: configPath, DataDir: dataDir, User: `ARUNET\alice`})
		if err != nil {
			t.Fatal(err)
		}
		runner.tasks = map[string][]byte{goldenWindowsTaskName: def}
		lockCalls := 0
		waitLock := func(d string, deadline time.Time) error {
			lockCalls++
			return nil
		}
		if err := StopWindowsNodeForJoin(runner, configPath, dataDir, waitLock); err != nil {
			t.Fatal(err)
		}
		calls := runner.recorded()
		if len(calls) != 3 || calls[1][3] != goldenWindowsTaskName || calls[2][1] != "/End" {
			t.Fatalf("calls = %v, want legacy query, ownership query, /End derived", calls)
		}
		if lockCalls != 1 {
			t.Fatalf("lock waits = %d, want 1", lockCalls)
		}
	})
	t.Run("missing task still waits lock", func(t *testing.T) {
		runner := &windowsXMLRunner{}
		lockCalls := 0
		waitLock := func(d string, deadline time.Time) error {
			lockCalls++
			return nil
		}
		if err := StopWindowsNodeForJoin(runner, configPath, dataDir, waitLock); err != nil {
			t.Fatal(err)
		}
		if lockCalls != 1 {
			t.Fatalf("lock waits = %d, want 1 even without a registered task", lockCalls)
		}
	})
	t.Run("lock timeout fails loud", func(t *testing.T) {
		runner := &windowsXMLRunner{}
		waitLock := func(d string, deadline time.Time) error {
			return errors.New("node.lock held by another node process")
		}
		err := StopWindowsNodeForJoin(runner, configPath, dataDir, waitLock)
		if err == nil || !strings.Contains(err.Error(), "node-still-running") {
			t.Fatalf("err = %v, want node-still-running", err)
		}
	})
	t.Run("legacy task fails loud without side effects", func(t *testing.T) {
		runner := &windowsXMLRunner{}
		runner.tasks = map[string][]byte{nodeServiceName: []byte("<Task></Task>")}
		err := StopWindowsNodeForJoin(runner, configPath, dataDir, func(string, time.Time) error { return nil })
		if !errors.Is(err, ErrLegacyWindowsNode) {
			t.Fatalf("err = %v, want legacy-node-install-detected", err)
		}
		assertQueryOnly(t, runner)
	})
	t.Run("foreign task fails loud without side effects", func(t *testing.T) {
		runner := &windowsXMLRunner{}
		foreignDef, err := WindowsTaskXML(ServiceSpec{ArUPath: `C:\other\aru.exe`, ConfigPath: `C:\other\install\node.json`, DataDir: `C:\other\install`, User: `ARUNET\alice`})
		if err != nil {
			t.Fatal(err)
		}
		runner.tasks = map[string][]byte{goldenWindowsTaskName: foreignDef}
		err = StopWindowsNodeForJoin(runner, configPath, dataDir, func(string, time.Time) error { return nil })
		if err == nil || !strings.Contains(err.Error(), "another install") {
			t.Fatalf("err = %v, want foreign-install refusal", err)
		}
		assertQueryOnly(t, runner)
	})
	t.Run("nil wait lock is rejected", func(t *testing.T) {
		runner := &windowsXMLRunner{}
		if err := StopWindowsNodeForJoin(runner, configPath, dataDir, nil); err == nil ||
			!strings.Contains(err.Error(), "node.lock wait") {
			t.Fatalf("err = %v, want explicit wait requirement", err)
		}
	})
}

// goldenWindowsTaskName 是 goldenWindowsSpec.ConfigPath 的派生任务名（已知
// 向量，独立于实现预计算）。改派生算法必须同步改这里与向量测试，否则固定
// 名/他安装的判别会漂移（#303）。
const goldenWindowsTaskName = "aru-node-ea7428d7f0c98103"

// WindowsNodeTaskName 已知向量（独立预计算，见 service.go 注释）：同一绝对路径
// 的大小写/分隔符/尾斜杠写法收敛到同一名字；相对、`.`、`..`、扩展与缺 share
// UNC 路径都拒绝。改算法或改身份边界时本测试变红。
func TestWindowsNodeTaskNameKnownVectors(t *testing.T) {
	cases := []struct {
		path string
		want string
	}{
		{`C:\Users\alice\AppData\Local\aru\node\node.json`, "aru-node-ea7428d7f0c98103"},
		{"C:/Users/alice/AppData/Local/aru/node/node.json", "aru-node-ea7428d7f0c98103"},
		{`c:\users\ALICE\appdata\local\aru\NODE\node.json`, "aru-node-ea7428d7f0c98103"},
		{`C:\Users\alice\AppData\Local\aru\node\node.json\`, "aru-node-ea7428d7f0c98103"},
		{`C:\\Users\alice\AppData\Local\aru\node\node.json`, "aru-node-ea7428d7f0c98103"},
		{`C:\Users\alice\AppData\Local\other\node\node.json`, "aru-node-d251fbd4f0e9fb32"},
		{`\\srv\share\aru\node\node.json`, "aru-node-46a9748674569997"},
	}
	for _, tc := range cases {
		got, err := WindowsNodeTaskName(tc.path)
		if err != nil || got != tc.want {
			t.Fatalf("WindowsNodeTaskName(%q) = %s, %v; want %s", tc.path, got, err, tc.want)
		}
	}
	for _, invalid := range []string{
		`relative\\node.json`,
		`C:\Users\alice\..\node.json`,
		`C:\Users\alice\.\node.json`,
		`\\srv\share\..\outside\node.json`,
		`\\?\C:\Users\alice\node.json`,
		`\\.\C:\Users\alice\node.json`,
		`\\server`,
	} {
		if _, err := WindowsNodeTaskName(invalid); err == nil {
			t.Fatalf("WindowsNodeTaskName(%q) accepted an invalid identity path", invalid)
		}
	}
}

// 三平台 golden 之一：LogonTrigger 带 UserId 绑定 spec.User（去掉 UserId
// 输出时本测试变红，#249）；动作 Command 是系统目录绝对 conhost（与节点
// 父身份校验同源，#303）；Arguments 以 --headless "<aru>" 开始、conhost
// 只出现在 Command（#303 独立审查 F4——实机取证实际 /XML 子命令多一层
// conhost，外层会把第二个 conhost 当客户命令）。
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
      <Command>C:\Windows\System32\conhost.exe</Command>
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

// TestInstallWindowsPersistsHeadlessTask 跨安装器边界：schtasks 实际读取的
// 临时 XML 字节必须与独立手写的期望一致（空格、&、Unicode、完整 Arguments，
// & 在文件字节里是 XML 实体 &amp;）；回退 cmd、改坏引号或丢开关即红。
func TestInstallWindowsPersistsHeadlessTask(t *testing.T) {
	spec, dir := hostSpec(t, `C:\Program Files\aru\aru.exe`, `C:\Users\李雷 & 阿花\AppData\Local\aru\节点\node.json`)
	runner := &windowsXMLRunner{}
	result, err := InstallNodeService(ServiceInstallOptions{
		ArUPath: spec.ArUPath, ConfigPath: spec.ConfigPath, DataDir: dir,
		Goos: "windows", User: spec.User, Runner: runner,
	})
	if err != nil {
		t.Fatal(err)
	}
	taskName, err := WindowsNodeTaskName(spec.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if wantPath := filepath.Join(dir, taskName+".task.xml"); result.DefinitionPath != wantPath {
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
	// single-conhost-xml（#303 独立审查 F4）：conhost 只在外层 Command 出现
	// 一次，Arguments 直接以 --headless "<aru>" node run 开始——第二个
	// conhost 会让外层把它当客户命令，aru 沦为它的参数。
	if got := strings.Count(decoded, "conhost.exe"); got != 1 {
		t.Fatalf("schtasks /Create payload contains conhost.exe %d times, want exactly once (outer Command):\n%s", got, decoded)
	}
	if !strings.Contains(decoded, "<Command>C:\\Windows\\System32\\conhost.exe</Command>") ||
		!strings.Contains(decoded, `<Arguments>--headless "C:\Program Files\aru\aru.exe" node run --config "C:\Users\李雷 &amp; 阿花\AppData\Local\aru\节点\node.json" --from-task</Arguments>`) {
		t.Fatalf("installed schtasks action diverges from the real launch chain:\n%s", decoded)
	}
	// 新形状定位判据：& 经 XML 实体往返后解出原路径。
	if got, err := parseWindowsTaskConfigPath(written); err != nil || got != spec.ConfigPath {
		t.Fatalf("locate got=%q err=%v, want %q", got, err, spec.ConfigPath)
	}
}
