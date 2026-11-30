package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/node"
)

// 走真实安装器落盘服务定义；只替换会启动实际用户服务的命令和会话探测。
func installLeaveTestService(t *testing.T, goos, home, config string) string {
	t.Helper()
	result, err := node.InstallNodeService(node.ServiceInstallOptions{
		ArUPath: filepath.Join(home, "aru"), ConfigPath: config, DataDir: filepath.Dir(config),
		Goos: goos, HomeDir: home, Runner: &leaveTestRunner{},
		SessionKind: func(node.CommandRunner) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	return result.DefinitionPath
}

func TestLeaveMissingTokenStillUninstallsUnixService(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		for _, ownership := range []string{"matching", "other-node", "unverifiable"} {
			t.Run(goos+"/"+ownership, func(t *testing.T) {
				testLeaveMissingTokenService(t, goos, ownership)
			})
		}
	}
}

func testLeaveMissingTokenService(t *testing.T, goos, ownership string) {
	t.Helper()
	dir, home := t.TempDir(), t.TempDir()
	config, token := prepareLeaveConfig(t, dir, "old-node-token")
	if err := os.Remove(token); err != nil {
		t.Fatal(err)
	}
	installedConfig := config
	var installedToken string
	if ownership != "matching" {
		currentDir := t.TempDir()
		if err := node.WriteNodeConfig(currentDir, node.NodeConfigFile{
			Gateway: "https://gateway.test", GatewayPin: "sha256:" + strings.Repeat("a", 64),
			Device: "current-node",
		}, "current-node-token"); err != nil {
			t.Fatal(err)
		}
		installedConfig = filepath.Join(currentDir, node.NodeConfigFilename)
		installedToken = filepath.Join(currentDir, node.NodeTokenFilename)
	}
	unit := installLeaveTestService(t, goos, home, installedConfig)
	// 保存安装器的实际落盘字节；拒绝卸载时必须原样保留。
	preserved := map[string][]byte{}
	if ownership == "unverifiable" {
		if err := os.Remove(installedConfig); err != nil {
			t.Fatal(err)
		}
	}
	var wantArgv [][]string
	if ownership == "matching" {
		wantArgv = [][]string{{"systemctl", "--user", "disable", "--now", "aru-node.service"}, {"systemctl", "--user", "daemon-reload"}}
		if goos == "darwin" {
			wantArgv = [][]string{{"launchctl", "bootout", fmt.Sprintf("gui/%d", os.Getuid()), unit}}
		}
	} else {
		paths := []string{unit, installedToken}
		if ownership == "other-node" {
			paths = append(paths, installedConfig)
		}
		for _, path := range paths {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			preserved[path] = data
		}
	}

	// Unix 的生产锁入口是 no-op；注入可观测边界验证卸载和删配置的时序。
	original := acquireLifecycleLock
	t.Cleanup(func() { acquireLifecycleLock = original })
	held, released := false, false
	acquireLifecycleLock = func(string) (func() error, error) {
		held = true
		return func() error {
			_, err := os.Stat(config)
			if ownership == "unverifiable" && err != nil || ownership != "unverifiable" && !os.IsNotExist(err) {
				t.Errorf("unexpected config state at lifecycle release: %v", err)
			}
			held, released = false, true
			return nil
		}, nil
	}
	runner := &upInstallTestRunner{run: func(_ string, _ ...string) ([]byte, error) {
		if !held {
			t.Error("service uninstall outside lifecycle lock")
		}
		return nil, nil
	}}
	deps := leaveDeps{
		goos: goos, home: func() (string, error) { return home, nil }, runner: runner,
		remove: func(string, string, string) error {
			t.Error("missing token must not attempt remote leave")
			return nil
		},
	}
	var stderr strings.Builder
	if code := runLeaveWithDeps([]string{"--config", config}, deps, io.Discard, &stderr); code != 1 {
		t.Errorf("exit=%d stderr=%q", code, stderr.String())
	}
	if !released || !reflect.DeepEqual(runner.calls, wantArgv) {
		t.Errorf("lifecycle released=%v service argv=%v, want %v", released, runner.calls, wantArgv)
	}
	for path, want := range preserved {
		if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, want) {
			t.Errorf("unexpected mutation of %q (read=%v)", path, err)
		}
	}
	if ownership == "matching" {
		if _, err := os.Stat(unit); !os.IsNotExist(err) {
			t.Errorf("matching service definition remains: %v", err)
		}
	}
	message := stderr.String()
	if ownership == "unverifiable" {
		if !strings.Contains(message, "无法核对已安装节点服务") {
			t.Errorf("missing ownership lookup error: %q", message)
		}
		return
	}
	if ownership == "other-node" && (!strings.Contains(message, "未卸载服务") || !strings.Contains(message, installedConfig)) {
		t.Errorf("missing skipped-service notice: %q", message)
	}
	if !strings.Contains(message, "控制端补偿命令：aru admin device remove --name device-a") || strings.Contains(message, "aru admin device remove --name current-node") {
		t.Errorf("wrong compensation: %q", message)
	}
}
