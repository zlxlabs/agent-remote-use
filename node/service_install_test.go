package node

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// recordingRunner 记录收到的全部 argv；生产里这些调用是真 launchctl /
// schtasks / systemctl，测试里一律注入 fake，不真装服务。
type recordingRunner struct {
	mu    sync.Mutex
	calls [][]string
}

func (r *recordingRunner) Run(name string, args ...string) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, append([]string{name}, args...))
	return nil, nil
}

func (r *recordingRunner) recorded() [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([][]string{}, r.calls...)
}

func assertCalls(t *testing.T, r *recordingRunner, want [][]string) {
	t.Helper()
	got := r.recorded()
	if len(got) != len(want) {
		t.Fatalf("calls = %v, want %v", got, want)
	}
	for i := range want {
		if strings.Join(got[i], " ") != strings.Join(want[i], " ") {
			t.Fatalf("call %d = %v, want %v", i, got[i], want[i])
		}
	}
}

type queryExitError struct {
	code    int
	message string
}

func (e queryExitError) Error() string { return e.message }
func (e queryExitError) ExitCode() int { return e.code }

func taskQueryExitError(taskName string, hresult uint32, message string) error {
	argv := strings.Join([]string{"schtasks", "/Query", "/TN", taskName, "/XML", "/HRESULT"}, " ")
	return fmt.Errorf("%s: %w\n%s", argv, queryExitError{code: int(int32(hresult)), message: message}, message)
}

type staticTaskQueryRunner struct {
	out   []byte
	calls [][]string
}

func (r *staticTaskQueryRunner) Run(name string, args ...string) ([]byte, error) {
	r.calls = append(r.calls, append([]string{name}, args...))
	return r.out, nil
}

func TestQueryWindowsTaskDefinitionRequiresValidXMLAndHRESULTArgv(t *testing.T) {
	for _, tc := range []struct {
		name string
		out  []byte
	}{
		{name: "empty success"},
		{name: "malformed xml", out: []byte("<Task>")},
		{name: "multiple roots", out: []byte("<Task/><Other/>")},
		{name: "non whitespace after root", out: []byte("<Task/>trailing")},
		{name: "odd utf16 xml", out: []byte{0xff, 0xfe, '<'}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &staticTaskQueryRunner{out: tc.out}
			if _, err := queryWindowsTaskDefinition(runner, "aru-node-test"); err == nil || !strings.Contains(err.Error(), "task-query-failed") {
				t.Fatalf("query err=%v, want task-query-failed for invalid rc0 XML", err)
			}
			want := [][]string{{"schtasks", "/Query", "/TN", "aru-node-test", "/XML", "/HRESULT"}}
			if !reflect.DeepEqual(runner.calls, want) {
				t.Fatalf("query argv=%v, want %v", runner.calls, want)
			}
		})
	}
}

func TestWindowsTaskQueryHRESULTClassification(t *testing.T) {
	for _, tc := range []struct {
		name       string
		code       uint32
		message    string
		wantAbsent bool
	}{
		{name: "file not found absent", code: 0x80070002, message: "The task does not exist", wantAbsent: true},
		{name: "path not found absent", code: 0x80070003, message: "The path was not found", wantAbsent: true},
		{name: "access denied despite argv task name", code: 0x80070005, message: `access denied for task aru-node-foreign`},
		{name: "other execution failure", code: 0x800700C1, message: "scheduler execution failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			missing, err := windowsTaskQueryMissing("aru-node-foreign", taskQueryExitError("aru-node-foreign", tc.code, tc.message))
			if tc.wantAbsent {
				if !missing || err != nil {
					t.Fatalf("missing=%v err=%v, want absent", missing, err)
				}
			} else if missing || err == nil {
				t.Fatalf("missing=%v err=%v, want query failure", missing, err)
			}
			if !tc.wantAbsent && !strings.Contains(err.Error(), "task-query-failed") {
				t.Fatalf("failure err=%v, want task-query-failed", err)
			}
		})
	}
	if missing, err := windowsTaskQueryMissing("aru-node-foreign", errors.New(`schtasks /Query /TN aru-node-foreign: ERROR: task aru-node-foreign does not exist`)); missing || err == nil {
		t.Fatalf("text-only absence accepted: missing=%v err=%v", missing, err)
	}
	if missing, err := windowsTaskQueryMissing("aru-node-foreign", nil); missing || err != nil {
		t.Fatalf("success classified as missing: missing=%v err=%v", missing, err)
	}
	if runtime.GOOS != "windows" {
		_, runnerErr := (execCommandRunner{}).Run("sh", "-c", "exit 1")
		if runnerErr == nil {
			t.Fatal("real command runner returned nil for exit 1")
		}
		var exitCoder interface{ ExitCode() int }
		if !errors.As(runnerErr, &exitCoder) || exitCoder.ExitCode() != 1 {
			t.Fatalf("wrapped real runner error lost exit code: %T %v", runnerErr, runnerErr)
		}
		if missing, err := windowsTaskQueryMissing("sh", runnerErr); missing || err == nil {
			t.Fatalf("argv task-name must not make real execution failure absent: missing=%v err=%v", missing, err)
		}
	}
}

func assertFileBytesAndPerm(t *testing.T, path string, want []byte, perm os.FileMode) {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != perm {
		t.Fatalf("%s perm = %v, want %v", path, fi.Mode().Perm(), perm)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s bytes mismatch:\n got:\n%s\nwant:\n%s", path, got, want)
	}
}

// hostSpec 构造安装流程用的 spec：ArUPath 用目标平台真实形状（不触盘），
// ConfigPath/DataDir 落在宿主可写临时目录（安装流程要在里面建目录写文件）。
// User 是 windows 登录触发账户的真实形状（darwin/linux 生成器不读）。
// 定义内容的字节形状（含带空格的目标平台路径）由 service_test.go 的 golden
// 锁；这里断言写盘字节与同 spec 的生成器输出一致。
func hostSpec(t *testing.T, aruPath, configPath string) (ServiceSpec, string) {
	t.Helper()
	dir := t.TempDir()
	return ServiceSpec{
		ArUPath:    aruPath,
		ConfigPath: configPath,
		DataDir:    dir,
		User:       `ARUNET\alice`,
	}, dir
}

// darwin 首装：写 plist（0644）后 launchctl bootstrap gui/<uid> <plist>，
// 没有其他命令。改坏 bootstrap 的 argv 或先跑命令后写盘，本测试变红。
func TestInstallDarwinFreshBootstraps(t *testing.T) {
	spec, dir := hostSpec(t, "/usr/local/bin/aru", "/Users/alice/Library/Application Support/aru/node/node.json")
	runner := &recordingRunner{}
	sessionChecks := 0
	home := t.TempDir()
	res, err := InstallNodeService(ServiceInstallOptions{
		ArUPath: spec.ArUPath, ConfigPath: spec.ConfigPath,
		DataDir: dir, HomeDir: home, UID: 501, Goos: "darwin",
		Runner:      runner,
		SessionKind: func(CommandRunner) error { sessionChecks++; return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	plistPath := filepath.Join(home, "Library", "LaunchAgents", "com.zlxlabs.aru-node.plist")
	if res.DefinitionPath != plistPath || res.Status != ServiceInstalled {
		t.Fatalf("res = %+v", res)
	}
	assertCalls(t, runner, [][]string{{"launchctl", "bootstrap", "gui/501", plistPath}})
	want, err := LaunchAgentPlist(spec)
	if err != nil {
		t.Fatal(err)
	}
	assertFileBytesAndPerm(t, plistPath, want, 0o644)
	if sessionChecks != 1 {
		t.Fatalf("session checks = %d, want 1", sessionChecks)
	}
	if _, err := os.Stat(filepath.Join(dir, "logs")); err != nil {
		t.Fatalf("logs dir not created: %v", err)
	}
}

// darwin 替换（已有定义但内容不同）：先 bootout 旧实例再 bootstrap 新定义。
func TestInstallDarwinReplaceBootoutsThenBootstraps(t *testing.T) {
	spec, dir := hostSpec(t, "/usr/local/bin/aru", "/Users/alice/Library/Application Support/aru/node/node.json")
	runner := &recordingRunner{}
	home := t.TempDir()
	plistPath := filepath.Join(home, "Library", "LaunchAgents", "com.zlxlabs.aru-node.plist")
	if err := os.MkdirAll(filepath.Dir(plistPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plistPath, []byte("<plist version=\"1.0\"></plist>\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := InstallNodeService(ServiceInstallOptions{
		ArUPath: spec.ArUPath, ConfigPath: spec.ConfigPath,
		DataDir: dir, HomeDir: home, UID: 501, Goos: "darwin",
		Runner:      runner,
		SessionKind: func(CommandRunner) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != ServiceReplaced {
		t.Fatalf("status = %q, want replaced", res.Status)
	}
	assertCalls(t, runner, [][]string{
		{"launchctl", "bootout", "gui/501/com.zlxlabs.aru-node"},
		{"launchctl", "bootstrap", "gui/501", plistPath},
	})
	want, err := LaunchAgentPlist(spec)
	if err != nil {
		t.Fatal(err)
	}
	assertFileBytesAndPerm(t, plistPath, want, 0o644)
}

// 三平台幂等且 Restart=false：已装定义内容相同时不写盘、不执行任何命令
// （darwin 连会话探测也不做）。改坏 changed 判定或默认行为，本测试变红。
func TestInstallUnchangedRunsNothing(t *testing.T) {
	for _, tc := range []struct {
		name string
		goos string
		// prepare 返回已注入宿主路径的安装选项、定义内容与宿主落点。
		prepare func(t *testing.T) (ServiceInstallOptions, []byte, string)
	}{
		{"darwin", "darwin", func(t *testing.T) (ServiceInstallOptions, []byte, string) {
			spec, dir := hostSpec(t, "/usr/local/bin/aru", "/Users/alice/Library/Application Support/aru/node/node.json")
			home := t.TempDir()
			def, err := LaunchAgentPlist(spec)
			if err != nil {
				t.Fatal(err)
			}
			return ServiceInstallOptions{
				ArUPath: spec.ArUPath, ConfigPath: spec.ConfigPath, DataDir: dir,
				HomeDir: home, UID: 501, Goos: "darwin",
				SessionKind: func(CommandRunner) error { t.Fatal("session must not be probed when unchanged"); return nil },
			}, def, filepath.Join(home, "Library", "LaunchAgents", "com.zlxlabs.aru-node.plist")
		}},
		{"windows", "windows", func(t *testing.T) (ServiceInstallOptions, []byte, string) {
			spec, dir := hostSpec(t, `C:\Program Files\aru\aru.exe`, `C:\Users\alice\AppData\Local\aru\node\node.json`)
			def, err := WindowsTaskXML(spec)
			if err != nil {
				t.Fatal(err)
			}
			return ServiceInstallOptions{ArUPath: spec.ArUPath, ConfigPath: spec.ConfigPath, DataDir: dir, Goos: "windows", User: spec.User},
				def, filepath.Join(dir, goldenWindowsTaskName+".task.xml")
		}},
		{"systemd", "", func(t *testing.T) (ServiceInstallOptions, []byte, string) {
			spec, dir := hostSpec(t, "/usr/local/bin/aru", "/home/alice/.local/share/aru/node/node.json")
			home := t.TempDir()
			def, err := SystemdUnit(spec)
			if err != nil {
				t.Fatal(err)
			}
			return ServiceInstallOptions{ArUPath: spec.ArUPath, ConfigPath: spec.ConfigPath, DataDir: dir, HomeDir: home},
				def, filepath.Join(home, ".config", "systemd", "user", "aru-node.service")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, def, defPath := tc.prepare(t)
			if err := os.MkdirAll(filepath.Dir(defPath), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(defPath, def, 0o600); err != nil {
				t.Fatal(err)
			}
			runner := &windowsXMLRunner{}
			if tc.name == "windows" {
				taskName, err := WindowsNodeTaskName(opts.ConfigPath)
				if err != nil {
					t.Fatal(err)
				}
				runner.tasks = map[string][]byte{taskName: def}
			}
			opts.Runner = runner
			opts.Restart = false
			res, err := InstallNodeService(opts)
			if err != nil {
				t.Fatal(err)
			}
			if res.Status != ServiceUnchanged {
				t.Fatalf("status = %q, want unchanged", res.Status)
			}
			if tc.name != "windows" {
				// windows 的定义相同分支也要 legacy 与派生任务探测（两条 /Query），
				// 只保证无写副作用；其他平台一个调用都不能发。
				assertCalls(t, &runner.recordingRunner, nil)
			}
			for _, c := range runner.recorded() {
				if c[1] != "/Query" {
					t.Fatalf("unchanged install issued a mutating call: %v", c)
				}
			}
		})
	}
}

// managername 的真实 stdout 字节是跨发布边界输入；改坏精确 Aqua 判据、
// TrimSpace，或重新接受旧形状，本测试变红。
func TestDarwinSessionKindFromManagerName(t *testing.T) {
	for _, tc := range []struct {
		name        string
		output      []byte
		wantErrPart string
	}{
		{name: "Aqua with trailing newline", output: []byte("Aqua\n")},
		{name: "SSH Background", output: []byte("Background\n"), wantErrPart: `launchd manager is "Background"`},
		{name: "legacy com.apple.launchd is rejected", output: []byte("com.apple.launchd\n"), wantErrPart: `launchd manager is "com.apple.launchd"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := darwinSessionKindFromManagerName(tc.output)
			if tc.wantErrPart == "" {
				if err != nil {
					t.Fatalf("error for managername stdout %q = %v, want nil", tc.output, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "service-install-requires-gui-session") ||
				!strings.Contains(err.Error(), tc.wantErrPart) {
				t.Fatalf("error for managername stdout %q = %v, want %q", tc.output, err, tc.wantErrPart)
			}
		})
	}
}

// darwin 非 Aqua 会话：安装报 service-install-requires-gui-session，不写
// plist、不执行任何命令。改坏会话探测的调用时机（写盘之后）或吞掉错误，
// 本测试变红。
func TestInstallDarwinNonAquaSessionFailsWithoutSideEffects(t *testing.T) {
	spec, dir := hostSpec(t, "/usr/local/bin/aru", "/Users/alice/Library/Application Support/aru/node/node.json")
	home := t.TempDir()
	runner := &recordingRunner{}
	_, err := InstallNodeService(ServiceInstallOptions{
		ArUPath: spec.ArUPath, ConfigPath: spec.ConfigPath,
		DataDir: dir, HomeDir: home, UID: 501, Goos: "darwin",
		Runner: runner,
		SessionKind: func(CommandRunner) error {
			return errors.New(`service-install-requires-gui-session: launchd manager is "Background", not the Aqua graphical session`)
		},
	})
	if err == nil || !strings.Contains(err.Error(), "service-install-requires-gui-session") {
		t.Fatalf("err = %v, want service-install-requires-gui-session", err)
	}
	if _, statErr := os.Stat(filepath.Join(home, "Library", "LaunchAgents")); !os.IsNotExist(statErr) {
		t.Fatalf("LaunchAgents dir created on failed session check: %v", statErr)
	}
	assertCalls(t, runner, nil)
}

// failingAtRunner 在第 n 次 Run（1-based）返回错误，之前照常记录；断言安装
// 流程中间一步失败立即上抛、不再执行后续命令。
type failingAtRunner struct {
	recordingRunner
	failAt int
	tasks  map[string][]byte
}

func (r *failingAtRunner) Run(name string, args ...string) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, append([]string{name}, args...))
	// schtasks 查询一律按真实 absent HRESULT 应答，不消耗 failAt；占用类调用照常计数失败。
	if name == "schtasks" && len(args) >= 4 && args[0] == "/Query" {
		if definition, ok := r.tasks[args[2]]; ok {
			return definition, nil
		}
		return nil, taskQueryExitError(args[2], 0x80070002, fmt.Sprintf("ERROR: task %s does not exist", args[2]))
	}
	if len(r.calls) == r.failAt {
		return nil, errors.New("schtasks: fake command failure")
	}
	return nil, nil
}

type serviceDefinitionFailureRunner struct {
	recordingRunner
	failAt                    int
	definitionPath            string
	payloads                  [][]byte
	obstructDefinitionOnError bool
}

func (r *serviceDefinitionFailureRunner) Run(name string, args ...string) ([]byte, error) {
	if _, err := r.recordingRunner.Run(name, args...); err != nil {
		return nil, err
	}
	definition, err := os.ReadFile(r.definitionPath)
	if err != nil {
		return nil, err
	}
	r.payloads = append(r.payloads, definition)
	if len(r.recorded()) == r.failAt {
		if r.obstructDefinitionOnError {
			if err := os.Remove(r.definitionPath); err != nil {
				return nil, err
			}
			if err := os.Mkdir(r.definitionPath, 0o755); err != nil {
				return nil, err
			}
			if err := os.WriteFile(filepath.Join(r.definitionPath, "keep"), []byte("block rollback"), 0o600); err != nil {
				return nil, err
			}
		}
		return nil, errors.New("fake service load failure")
	}
	return nil, nil
}

// windows 幂等并入 TestInstallUnchangedRunsNothing。

// macOS / Linux 加载命令失败后恢复定义文件；再次安装必须重新执行加载命令。
// runner 在每次 argv 调用时读取真实定义文件，锁定文件字节先于加载命令发布。
func TestInstallDarwinAndSystemdLoadFailureRollsBackAndRetries(t *testing.T) {
	for _, tc := range []struct {
		name                string
		goos                string
		existed             bool
		failAt              int
		wantError           string
		wantOldAfterFailure bool
		wantStatus          string
		wantCalls           func(string) [][]string
	}{
		{
			name: "darwin fresh", goos: "darwin", failAt: 1,
			wantError: "bootstrap launchd service", wantStatus: ServiceInstalled,
			wantCalls: func(path string) [][]string {
				bootstrap := []string{"launchctl", "bootstrap", "gui/501", path}
				return [][]string{bootstrap, bootstrap}
			},
		},
		{
			name: "darwin replace bootstrap failure", goos: "darwin", existed: true, failAt: 2,
			wantError: "bootstrap launchd service", wantStatus: ServiceInstalled,
			wantCalls: func(path string) [][]string {
				bootout := []string{"launchctl", "bootout", "gui/501/com.zlxlabs.aru-node"}
				bootstrap := []string{"launchctl", "bootstrap", "gui/501", path}
				return [][]string{bootout, bootstrap, bootstrap}
			},
		},
		{
			name: "darwin bootout failure", goos: "darwin", existed: true, failAt: 1,
			wantError: "unload existing launchd service before replace", wantOldAfterFailure: true, wantStatus: ServiceReplaced,
			wantCalls: func(path string) [][]string {
				bootout := []string{"launchctl", "bootout", "gui/501/com.zlxlabs.aru-node"}
				bootstrap := []string{"launchctl", "bootstrap", "gui/501", path}
				return [][]string{bootout, bootout, bootstrap}
			},
		},
		{
			name: "linux fresh", goos: "linux", failAt: 2,
			wantError: "enable systemd user service", wantStatus: ServiceInstalled,
			wantCalls: func(string) [][]string {
				reload := []string{"systemctl", "--user", "daemon-reload"}
				enable := []string{"systemctl", "--user", "enable", "--now", "aru-node.service"}
				return [][]string{reload, enable, reload, enable}
			},
		},
		{
			name: "linux replace", goos: "linux", existed: true, failAt: 2,
			wantError: "restart systemd user service", wantOldAfterFailure: true, wantStatus: ServiceReplaced,
			wantCalls: func(string) [][]string {
				reload := []string{"systemctl", "--user", "daemon-reload"}
				restart := []string{"systemctl", "--user", "restart", "aru-node.service"}
				return [][]string{reload, restart, reload, restart}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec, dir := hostSpec(t, "/usr/local/bin/aru", "/home/alice/.local/share/aru/node/node.json")
			home := t.TempDir()
			definitionPath := filepath.Join(home, "Library", "LaunchAgents", "com.zlxlabs.aru-node.plist")
			if tc.goos == "linux" {
				definitionPath = filepath.Join(home, ".config", "systemd", "user", "aru-node.service")
			}
			oldDef := []byte("original service definition bytes\n")
			if tc.existed {
				if err := os.MkdirAll(filepath.Dir(definitionPath), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(definitionPath, oldDef, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var wantDef []byte
			var err error
			if tc.goos == "darwin" {
				wantDef, err = LaunchAgentPlist(spec)
			} else {
				wantDef, err = SystemdUnit(spec)
			}
			if err != nil {
				t.Fatal(err)
			}
			runner := &serviceDefinitionFailureRunner{failAt: tc.failAt, definitionPath: definitionPath}
			opts := ServiceInstallOptions{
				ArUPath: spec.ArUPath, ConfigPath: spec.ConfigPath, DataDir: dir,
				HomeDir: home, UID: 501, Goos: tc.goos, Runner: runner,
				SessionKind: func(CommandRunner) error { return nil },
			}
			if _, err := InstallNodeService(opts); err == nil || !strings.Contains(err.Error(), tc.wantError) || !strings.Contains(err.Error(), "fake service load failure") {
				t.Fatalf("first install err = %v, want %q and fake load failure", err, tc.wantError)
			}
			if len(runner.payloads) != tc.failAt {
				t.Fatalf("first install definition payload count = %d, want %d", len(runner.payloads), tc.failAt)
			}
			for i, payload := range runner.payloads {
				if !bytes.Equal(payload, wantDef) {
					t.Fatalf("first install payload %d = %d bytes, want generated definition %d bytes", i, len(payload), len(wantDef))
				}
			}
			if tc.wantOldAfterFailure {
				assertFileBytesAndPerm(t, definitionPath, oldDef, 0o600)
			} else if _, err := os.Stat(definitionPath); !os.IsNotExist(err) {
				t.Fatalf("definition after failed load: stat err = %v, want not-exist", err)
			}

			res, err := InstallNodeService(opts)
			if err != nil {
				t.Fatalf("retry install: %v", err)
			}
			wantPerm := os.FileMode(0o644)
			if tc.wantOldAfterFailure {
				wantPerm = 0o600
			}
			if res.DefinitionPath != definitionPath || res.Status != tc.wantStatus {
				t.Fatalf("retry result = %+v, want path %s status %s", res, definitionPath, tc.wantStatus)
			}
			assertFileBytesAndPerm(t, definitionPath, wantDef, wantPerm)
			assertCalls(t, &runner.recordingRunner, tc.wantCalls(definitionPath))
			if len(runner.payloads) != len(tc.wantCalls(definitionPath)) {
				t.Fatalf("total definition payloads = %d, want one per argv call %d", len(runner.payloads), len(tc.wantCalls(definitionPath)))
			}
			for i, payload := range runner.payloads {
				if !bytes.Equal(payload, wantDef) {
					t.Fatalf("definition payload %d = %d bytes, want generated definition %d bytes", i, len(payload), len(wantDef))
				}
			}
		})
	}
}

func TestInstallSystemdReportsLoadAndRollbackFailures(t *testing.T) {
	spec, dir := hostSpec(t, "/usr/local/bin/aru", "/home/alice/.local/share/aru/node/node.json")
	home := t.TempDir()
	definitionPath := filepath.Join(home, ".config", "systemd", "user", "aru-node.service")
	runner := &serviceDefinitionFailureRunner{
		failAt: 2, definitionPath: definitionPath, obstructDefinitionOnError: true,
	}
	_, err := InstallNodeService(ServiceInstallOptions{
		ArUPath: spec.ArUPath, ConfigPath: spec.ConfigPath, DataDir: dir,
		HomeDir: home, Goos: "linux", Runner: runner,
	})
	if err == nil || !strings.Contains(err.Error(), "fake service load failure") || !strings.Contains(err.Error(), "rollback service definition:") {
		t.Fatalf("err = %v, want original load and rollback errors", err)
	}
	if _, statErr := os.Stat(definitionPath); statErr != nil {
		t.Fatalf("runner obstruction missing: %v", statErr)
	}
}

// systemd 首装：daemon-reload 后 enable --now；unit 落 ~/.config/systemd/user
// （0644）。替换：daemon-reload 后 restart（enable 状态保持，无需重跑）。
func TestInstallSystemdFreshAndReplace(t *testing.T) {
	for _, tc := range []struct {
		existed    bool
		wantStatus string
		wantCalls  [][]string
	}{
		{false, ServiceInstalled, [][]string{
			{"systemctl", "--user", "daemon-reload"},
			{"systemctl", "--user", "enable", "--now", "aru-node.service"},
		}},
		{true, ServiceReplaced, [][]string{
			{"systemctl", "--user", "daemon-reload"},
			{"systemctl", "--user", "restart", "aru-node.service"},
		}},
	} {
		spec, dir := hostSpec(t, "/usr/local/bin/aru", "/home/alice/.local/share/aru/node/node.json")
		home := t.TempDir()
		runner := &recordingRunner{}
		if tc.existed {
			unitPath := filepath.Join(home, ".config", "systemd", "user", "aru-node.service")
			if err := os.MkdirAll(filepath.Dir(unitPath), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(unitPath, []byte("[Unit]\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		res, err := InstallNodeService(ServiceInstallOptions{
			ArUPath: spec.ArUPath, ConfigPath: spec.ConfigPath,
			DataDir: dir, HomeDir: home, Runner: runner,
		})
		if err != nil {
			t.Fatal(err)
		}
		unitPath := filepath.Join(home, ".config", "systemd", "user", "aru-node.service")
		if res.DefinitionPath != unitPath || res.Status != tc.wantStatus {
			t.Fatalf("res = %+v, want path %s status %s", res, unitPath, tc.wantStatus)
		}
		assertCalls(t, runner, tc.wantCalls)
		want, err := SystemdUnit(spec)
		if err != nil {
			t.Fatal(err)
		}
		assertFileBytesAndPerm(t, unitPath, want, 0o644)
	}
}

// systemd 幂等并入 TestInstallUnchangedRunsNothing。

// 相对路径与相对数据目录在写盘与执行命令之前拒绝。
func TestInstallRejectsRelativePathsBeforeSideEffects(t *testing.T) {
	runner := &recordingRunner{}
	_, err := InstallNodeService(ServiceInstallOptions{
		ArUPath: "relative/aru", ConfigPath: "/x/node.json", DataDir: t.TempDir(),
		Runner: runner,
	})
	if err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Fatalf("err = %v, want relative-path error", err)
	}
	_, err = InstallNodeService(ServiceInstallOptions{
		ArUPath: "/usr/local/bin/aru", ConfigPath: "/x/node.json", DataDir: "rel/dir",
		Runner: runner,
	})
	if err == nil || !strings.Contains(err.Error(), "data dir") {
		t.Fatalf("err = %v, want relative data dir error", err)
	}
	assertCalls(t, runner, nil)
}
