package node

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// unchangedServiceRestartFixture 准备一份已安装且字节相同的服务定义；固定较早
// 的修改时间和权限，令意外重写除了内容差异外也可被观测。
func unchangedServiceRestartFixture(t *testing.T, goos string) (ServiceInstallOptions, string, []byte) {
	t.Helper()
	var spec ServiceSpec
	var dir string
	if goos == "windows" {
		spec, dir = hostSpec(t, `C:\Program Files\aru\aru.exe`, `C:\Users\alice\AppData\Local\aru\node\node.json`)
	} else {
		spec, dir = hostSpec(t, "/usr/local/bin/aru", "/home/alice/.local/share/aru/node/node.json")
	}
	home := t.TempDir()
	opts := ServiceInstallOptions{
		ArUPath: spec.ArUPath, ConfigPath: spec.ConfigPath, DataDir: dir,
		Goos: goos, HomeDir: home, UID: 501, User: spec.User,
		SessionKind: func(CommandRunner) error { t.Fatal("session must not be probed for an unchanged restart"); return nil },
	}
	var definitionPath string
	var definition []byte
	var err error
	switch goos {
	case "darwin":
		definitionPath = filepath.Join(home, "Library", "LaunchAgents", nodeServiceLabel+".plist")
		definition, err = LaunchAgentPlist(spec)
	case "windows":
		definitionPath = filepath.Join(dir, goldenWindowsTaskName+".task.xml")
		definition, err = WindowsTaskXML(spec)
	default:
		definitionPath = filepath.Join(home, ".config", "systemd", "user", nodeServiceName+".service")
		definition, err = SystemdUnit(spec)
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(definitionPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(definitionPath, definition, 0o600); err != nil {
		t.Fatal(err)
	}
	fixedMTime := time.Date(2000, time.January, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(definitionPath, fixedMTime, fixedMTime); err != nil {
		t.Fatal(err)
	}
	return opts, definitionPath, definition
}

func assertDefinitionUnwritten(t *testing.T, path string, want []byte, wantMTime time.Time) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 || !info.ModTime().Equal(wantMTime) {
		t.Fatalf("definition metadata = mode %v, mtime %v; want mode 0600 and mtime %v", info.Mode().Perm(), info.ModTime(), wantMTime)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("definition bytes changed: got %d bytes, want original %d bytes", len(got), len(want))
	}
}

// 定义相同且 Restart=true 时必须执行精确的平台重启 argv，且不重写定义；
// 改坏各平台的条件或 argv 时，runner 的实际调用断言变红。
func TestInstallUnchangedRestartRunsPlatformPrimitive(t *testing.T) {
	for _, tc := range []struct {
		name      string
		goos      string
		wantCalls [][]string
	}{
		{"darwin", "darwin", [][]string{{"launchctl", "kickstart", "-k", "gui/501/" + nodeServiceLabel}}},
		{"windows", "windows", [][]string{
			{"schtasks", "/Query", "/TN", nodeServiceName, "/XML", "/HRESULT"},
			{"schtasks", "/Query", "/TN", goldenWindowsTaskName, "/XML", "/HRESULT"},
			{"schtasks", "/Run", "/TN", goldenWindowsTaskName},
		}},
		{"linux", "linux", [][]string{{"systemctl", "--user", "restart", nodeServiceName + ".service"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, definitionPath, definition := unchangedServiceRestartFixture(t, tc.goos)
			fixedMTime := time.Date(2000, time.January, 2, 3, 4, 5, 0, time.UTC)
			runner := &windowsXMLRunner{}
			if tc.goos == "windows" {
				runner.tasks = map[string][]byte{goldenWindowsTaskName: definition}
			}
			opts.Runner = runner
			opts.Restart = true
			res, err := InstallNodeService(opts)
			if err != nil {
				t.Fatal(err)
			}
			if res.Status != ServiceUnchanged || res.DefinitionPath != definitionPath {
				t.Fatalf("result = %+v, want unchanged definition at %s", res, definitionPath)
			}
			assertCalls(t, &runner.recordingRunner, tc.wantCalls)
			assertDefinitionUnwritten(t, definitionPath, definition, fixedMTime)
		})
	}
}

// 重启原语失败立即返回；Windows 的 End 失败后不得 Run，任何平台都不能吞掉命令错误。
func TestInstallUnchangedRestartFailureFailsFast(t *testing.T) {
	for _, tc := range []struct {
		name          string
		goos          string
		failAt        int
		wantCallCount int
	}{
		{"darwin kickstart", "darwin", 1, 1},
		{"windows run", "windows", 3, 3},
		{"linux restart", "linux", 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, _, definition := unchangedServiceRestartFixture(t, tc.goos)
			runner := &failingAtRunner{failAt: tc.failAt}
			if tc.goos == "windows" {
				taskName, err := WindowsNodeTaskName(opts.ConfigPath)
				if err != nil {
					t.Fatal(err)
				}
				runner.tasks = map[string][]byte{taskName: definition}
			}
			opts.Runner = runner
			opts.Restart = true
			if _, err := InstallNodeService(opts); err == nil {
				t.Fatal("InstallNodeService succeeded after restart command failure")
			}
			if calls := runner.recorded(); len(calls) != tc.wantCallCount {
				t.Fatalf("calls = %v, want %d calls before fail-fast return", calls, tc.wantCallCount)
			}
		})
	}
}
