package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestLeaveMissingTokenStillUninstallsUnixService(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		t.Run(goos, func(t *testing.T) {
			dir, home := t.TempDir(), t.TempDir()
			config, token := prepareLeaveConfig(t, dir, "node-token")
			if err := os.Remove(token); err != nil {
				t.Fatal(err)
			}
			unit := filepath.Join(home, ".config", "systemd", "user", "aru-node.service")
			wantArgv := [][]string{{"systemctl", "--user", "disable", "--now", "aru-node.service"}, {"systemctl", "--user", "daemon-reload"}}
			if goos == "darwin" {
				unit = filepath.Join(home, "Library", "LaunchAgents", "com.zlxlabs.aru-node.plist")
				wantArgv = [][]string{{"launchctl", "bootout", fmt.Sprintf("gui/%d", os.Getuid()), unit}}
			}
			if err := os.MkdirAll(filepath.Dir(unit), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(unit, []byte("service definition"), 0o600); err != nil {
				t.Fatal(err)
			}

			// Unix 的生产锁入口是 no-op；注入可观测边界验证卸载和删配置的时序。
			original := acquireLifecycleLock
			t.Cleanup(func() { acquireLifecycleLock = original })
			held, released := false, false
			acquireLifecycleLock = func(string) (func() error, error) {
				held = true
				return func() error {
					if _, err := os.Stat(config); !os.IsNotExist(err) {
						t.Errorf("config still present at lifecycle release: %v", err)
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
			for _, path := range []string{config, unit} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Errorf("local node state remains at %q: %v", path, err)
				}
			}
			if !strings.Contains(stderr.String(), "控制端补偿命令：aru admin device remove --name device-a") {
				t.Errorf("missing compensation: %q", stderr.String())
			}
		})
	}
}
