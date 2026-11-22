package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/node"
)

// fakeDoctorSeqRunner 按调用序应答：windows 的 doctor 先经 schtasks
// /Query /XML /HRESULT 读任务定义（定位 node.json），再探测服务状态，两次调用返回
// 不同输出；argv 全量记录供断言。
type fakeDoctorSeqRunner struct {
	calls [][]string
	outs  [][]byte
	errs  []error
}

func (f *fakeDoctorSeqRunner) Run(name string, args ...string) ([]byte, error) {
	if name == "schtasks" && len(args) > 0 && args[0] == "/Query" &&
		(len(args) != 5 || args[3] != "/XML" || args[4] != "/HRESULT") {
		return nil, fmt.Errorf("unexpected schtasks query argv %v; want /Query /TN <task> /XML /HRESULT", args)
	}
	i := len(f.calls)
	f.calls = append(f.calls, append([]string{name}, args...))
	if i < len(f.errs) && f.errs[i] != nil {
		var out []byte
		if i < len(f.outs) {
			out = f.outs[i]
		}
		return out, f.errs[i]
	}
	if i < len(f.outs) {
		return f.outs[i], nil
	}
	return nil, nil
}

// doctorNodeDefBytes 用生成器真实字节产出指向 cfgPath 的服务定义
// （windows 生成器校验盘符路径，不在此列；其定义经 schtasks 查询取回）。
func doctorNodeDefBytes(t *testing.T, goos, cfgPath, dataDir string) []byte {
	t.Helper()
	spec := node.ServiceSpec{ArUPath: "/usr/local/bin/aru", ConfigPath: cfgPath, DataDir: dataDir}
	var gen func() ([]byte, error)
	switch goos {
	case "darwin":
		gen = func() ([]byte, error) { return node.LaunchAgentPlist(spec) }
	case "linux":
		gen = func() ([]byte, error) { return node.SystemdUnit(spec) }
	default:
		t.Fatalf("on-disk definitions are darwin/linux only, got %s", goos)
	}
	def, err := gen()
	if err != nil {
		t.Fatal(err)
	}
	return def
}

// writeDoctorNodeDefinition 把服务定义写到注入 home 的真实布局位置，返回
// 定义路径（错误信息断言用它）。
func writeDoctorNodeDefinition(t *testing.T, goos, home, cfgPath, dataDir string) string {
	t.Helper()
	var path string
	if goos == "darwin" {
		path = filepath.Join(home, "Library", "LaunchAgents", doctorNodeServiceLabel+".plist")
	} else {
		path = filepath.Join(home, ".config", "systemd", "user", doctorNodeServiceUnit)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, doctorNodeDefBytes(t, goos, cfgPath, dataDir), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// writeDoctorNodeConfigAt 在任意目录写出合法 node.json（join --data-dir 的
// 自定义目录形状），返回配置路径。
func writeDoctorNodeConfigAt(t *testing.T, dir, pin string) string {
	t.Helper()
	if err := node.WriteNodeConfig(dir, node.NodeConfigFile{
		Gateway: "https://10.7.0.1:8443", GatewayPin: pin, Device: "win1",
	}, "aru-node-secret-token"); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, node.NodeConfigFilename)
}

// TestDoctorNodeConfigResolutionPriority 锁 #266 的查找顺序：显式 --config >
// 已安装服务定义 > 默认数据目录；服务定义存在但坏时 fail fast 且错误含定义
// 路径。选择哪个 node.json 用「node-gateway 检查实际拿到的 pin」观测：两份
// 配置 pin 不同，谁被读到谁进 gatewayReach。
func TestDoctorNodeConfigResolutionPriority(t *testing.T) {
	defaultPin := "sha256:" + strings.Repeat("cd", 32)
	customPin := "sha256:" + strings.Repeat("ef", 32)
	newReachRecorder := func() (recorded func() string, hook func(string, string) error) {
		pin := ""
		return func() string { return pin },
			func(_, p string) error { pin = p; return nil }
	}
	newNodeDeps := func(goos string, runner node.CommandRunner) doctorDeps {
		deps := newDoctorDeps()
		deps.goos = goos
		deps.run = runner
		return deps
	}
	assertNodeRole := func(t *testing.T, rep *doctorReport) {
		t.Helper()
		if !slices.Contains(rep.Roles, "node") {
			t.Fatalf("roles=%v, want node", rep.Roles)
		}
	}
	// 服务定义探测失败只记 warn，不影响角色判定与 pin 观测。
	idleRunner := &fakeDoctorSeqRunner{errs: []error{errors.New("inactive")}}

	t.Run("definition beats default dir", func(t *testing.T) {
		home, _, dataDir := doctorTestEnv(t)
		writeDoctorNodeFixture(t, dataDir) // 默认目录也有一份，pin 不同
		customPath := writeDoctorNodeConfigAt(t, filepath.Join(t.TempDir(), "aru node custom"), customPin)
		writeDoctorNodeDefinition(t, "linux", home, customPath, filepath.Dir(customPath))
		record, hook := newReachRecorder()
		deps := newNodeDeps("linux", idleRunner)
		deps.gatewayReach = hook
		rep, err := runDoctorReport(deps, doctorOptions{})
		if err != nil {
			t.Fatal(err)
		}
		assertNodeRole(t, rep)
		if record() != customPin {
			t.Fatalf("pin=%q, want custom %q (definition must win over default dir)", record(), customPin)
		}
	})

	t.Run("explicit config beats definition", func(t *testing.T) {
		home, _, dataDir := doctorTestEnv(t)
		writeDoctorNodeFixture(t, dataDir)
		customPath := writeDoctorNodeConfigAt(t, filepath.Join(t.TempDir(), "aru node custom"), customPin)
		writeDoctorNodeDefinition(t, "darwin", home, customPath, filepath.Dir(customPath))
		explicitPath := writeDoctorNodeConfigAt(t, filepath.Join(t.TempDir(), "explicit node"), defaultPin)
		cwd, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		relativePath, err := filepath.Rel(cwd, explicitPath)
		if err != nil {
			t.Fatal(err)
		}
		resolvedPath, err := doctorLocateNodeConfig(doctorDeps{goos: "darwin"}, relativePath)
		absolutePath, absErr := filepath.Abs(relativePath)
		if err != nil || absErr != nil || resolvedPath != absolutePath {
			t.Fatalf("relative doctor config=%q err=%v, want %q (abs err %v)", resolvedPath, err, absolutePath, absErr)
		}
		record, hook := newReachRecorder()
		deps := newNodeDeps("darwin", idleRunner)
		deps.gatewayReach = hook
		deps.uid = func() (string, error) { return "501", nil }
		rep, err := runDoctorReport(deps, doctorOptions{nodeConfig: explicitPath})
		if err != nil {
			t.Fatal(err)
		}
		assertNodeRole(t, rep)
		if record() != defaultPin {
			t.Fatalf("pin=%q, want default %q (explicit --config must win)", record(), defaultPin)
		}
	})

	t.Run("no definition falls back to default dir", func(t *testing.T) {
		_, _, dataDir := doctorTestEnv(t)
		writeDoctorNodeFixture(t, dataDir)
		record, hook := newReachRecorder()
		deps := newNodeDeps("linux", idleRunner)
		deps.gatewayReach = hook
		rep, err := runDoctorReport(deps, doctorOptions{})
		if err != nil {
			t.Fatal(err)
		}
		assertNodeRole(t, rep)
		if record() != defaultPin {
			t.Fatalf("pin=%q, want default-dir pin %q", record(), defaultPin)
		}
	})

	t.Run("definition without --config fails fast naming definition", func(t *testing.T) {
		home, _, dataDir := doctorTestEnv(t)
		writeDoctorNodeFixture(t, dataDir)
		customPath := writeDoctorNodeConfigAt(t, filepath.Join(t.TempDir(), "aru node custom"), customPin)
		defPath := writeDoctorNodeDefinition(t, "linux", home, customPath, filepath.Dir(customPath))
		def, err := os.ReadFile(defPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(defPath,
			[]byte(strings.Replace(string(def), `--config "`+customPath+`"`, "", 1)), 0o644); err != nil {
			t.Fatal(err)
		}
		deps := newNodeDeps("linux", idleRunner)
		_, err = runDoctorReport(deps, doctorOptions{})
		if err == nil || errors.Is(err, errNoDoctorRole) {
			t.Fatalf("err=%v, want fail fast error naming the definition, not %v", err, errNoDoctorRole)
		}
		if !strings.Contains(err.Error(), defPath) {
			t.Fatalf("err=%q, want definition path %q", err, defPath)
		}
	})

	t.Run("definition pointing to missing file fails fast naming definition", func(t *testing.T) {
		home, _, dataDir := doctorTestEnv(t)
		writeDoctorNodeFixture(t, dataDir)
		missing := filepath.Join(t.TempDir(), "gone", node.NodeConfigFilename)
		defPath := writeDoctorNodeDefinition(t, "darwin", home, missing, filepath.Dir(missing))
		deps := newNodeDeps("darwin", idleRunner)
		deps.uid = func() (string, error) { return "501", nil }
		_, err := runDoctorReport(deps, doctorOptions{})
		if err == nil || errors.Is(err, errNoDoctorRole) {
			t.Fatalf("err=%v, want fail fast error, not silent fallback", err)
		}
		if !strings.Contains(err.Error(), defPath) {
			t.Fatalf("err=%q, want definition path %q", err, defPath)
		}
	})

	t.Run("explicit config missing file fails fast", func(t *testing.T) {
		_, _, dataDir := doctorTestEnv(t)
		writeDoctorNodeFixture(t, dataDir)
		deps := newNodeDeps("linux", idleRunner)
		missing := filepath.Join(t.TempDir(), "nope", node.NodeConfigFilename)
		_, err := runDoctorReport(deps, doctorOptions{nodeConfig: missing})
		if err == nil || !strings.Contains(err.Error(), missing) {
			t.Fatalf("err=%v, want unreadable error naming %q", err, missing)
		}
	})
}

func TestDoctorNodeServiceCheckArgvPerPlatform(t *testing.T) {
	cases := []struct {
		goos    string
		wantArg []string
		want    string
	}{
		{"darwin", []string{"launchctl", "print", "gui/501/" + doctorNodeServiceLabel}, "ok"},
		{"linux", []string{"systemctl", "--user", "is-active", doctorNodeServiceUnit}, "ok"},
		{"windows", nil, "ok"}, // 派生名依赖 XDG_DATA_HOME（doctorTestEnv 设置），循环体内构造
	}
	for _, tc := range cases {
		t.Run(tc.goos, func(t *testing.T) {
			_, _, dataDir := doctorTestEnv(t)
			writeDoctorNodeFixture(t, dataDir)
			probeCall := 0
			var runner *fakeDoctorSeqRunner
			if tc.goos == "windows" {
				// doctor 先经 locator 定位 node.json：legacy 探测（查询失败含任务
				// 名按不在册）→ 派生名查询失败回落默认目录；随后 runNodeChecks
				// 再探测 legacy（不在册）与任务状态（第 4 次调用）。
				runner = &fakeDoctorSeqRunner{
					errs: doctorWindowsTaskAbsentSeq(t),
					outs: [][]byte{nil, nil, nil, []byte("Running\n")},
				}
				probeCall = 3
			} else {
				runner = &fakeDoctorSeqRunner{outs: [][]byte{[]byte("Running\n")}}
			}
			deps := newDoctorDeps()
			deps.goos = tc.goos
			deps.run = runner
			deps.uid = func() (string, error) { return "501", nil }
			deps.gatewayReach = func(string, string) error { return nil }
			rep, err := runDoctorReport(deps, doctorOptions{})
			if err != nil {
				t.Fatal(err)
			}
			wantArg := tc.wantArg
			if tc.goos == "windows" {
				wantArg = []string{"powershell", "-NoProfile", "-NonInteractive", "-Command",
					"(Get-ScheduledTask -TaskName '" + doctorWindowsDerivedTaskName(t) + "').State"}
			}
			if !equalStrings(runner.calls[probeCall], wantArg) {
				t.Fatalf("argv=%v, want %v", runner.calls[probeCall], wantArg)
			}
			if rep.Checks[0].Name != "node-service" || rep.Checks[0].Status != tc.want {
				t.Fatalf("check=%+v", rep.Checks[0])
			}
		})
	}
	// 计划任务存在但没在 Running（Ready）：记 warn，不把 XML 细节当判据。
	t.Run("windows ready not running", func(t *testing.T) {
		_, _, dataDir := doctorTestEnv(t)
		writeDoctorNodeFixture(t, dataDir)
		runner := &fakeDoctorSeqRunner{
			errs: doctorWindowsTaskAbsentSeq(t),
			outs: [][]byte{nil, nil, nil, []byte("Ready\n")},
		}
		deps := newDoctorDeps()
		deps.goos = "windows"
		deps.run = runner
		deps.gatewayReach = func(string, string) error { return nil }
		rep, err := runDoctorReport(deps, doctorOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if rep.Checks[0].Status != "warn" {
			t.Fatalf("check=%+v, want warn", rep.Checks[0])
		}
	})
}

type doctorTaskQueryExitError struct {
	code int
	text string
}

func (e doctorTaskQueryExitError) Error() string { return e.text }
func (e doctorTaskQueryExitError) ExitCode() int { return e.code }

func doctorTaskAbsentError(name string) error {
	argv := strings.Join([]string{"schtasks", "/Query", "/TN", name, "/XML", "/HRESULT"}, " ")
	hresult := uint32(0x80070002)
	return fmt.Errorf("%s: %w\nERROR: task %s does not exist", argv,
		doctorTaskQueryExitError{code: int(int32(hresult)), text: "task not found"}, name)
}

// doctorWindowsTaskAbsentSeq 为 locator 的 legacy/派生查询和 runNodeChecks legacy
// 查询提供真实 absent HRESULT 形状的三态输入。
func doctorWindowsTaskAbsentSeq(t *testing.T) []error {
	t.Helper()
	return []error{doctorTaskAbsentError("aru-node"), doctorTaskAbsentError(doctorWindowsDerivedTaskName(t)), doctorTaskAbsentError("aru-node")}
}

// doctorWindowsDerivedTaskName 返回默认数据目录 node.json 派生的任务名：
// doctor 无显式 --config 时按它查询，服务状态探测也用同一名字。
func doctorWindowsDerivedTaskName(t *testing.T) string {
	t.Helper()
	defaultDir, err := node.DefaultNodeDataDir()
	if err != nil {
		t.Fatal(err)
	}
	taskName, err := node.WindowsNodeTaskName(filepath.Join(defaultDir, node.NodeConfigFilename))
	if err != nil {
		t.Fatal(err)
	}
	return taskName
}
