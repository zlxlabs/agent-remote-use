package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/zlxlabs/agent-remote-use/node"
	"github.com/zlxlabs/agent-remote-use/proto"
)

type leaveTestRunner struct {
	calls [][]string
}

func (r *leaveTestRunner) Run(name string, args ...string) ([]byte, error) {
	r.calls = append(r.calls, append([]string{name}, args...))
	return nil, nil
}

func prepareLeaveConfig(t *testing.T, dir, token string) (string, string) {
	t.Helper()
	config := filepath.Join(dir, node.NodeConfigFilename)
	if err := node.WriteNodeConfig(dir, node.NodeConfigFile{
		Gateway: "https://gateway.test", GatewayPin: "sha256:" + strings.Repeat("a", 64),
		Device: "device-a",
	}, token); err != nil {
		t.Fatal(err)
	}
	return config, filepath.Join(dir, node.NodeTokenFilename)
}

func TestLeaveUninstallsServiceAndOnlyRemovesNodeFilesAfterRemoteSuccess(t *testing.T) {
	dir, home := t.TempDir(), t.TempDir()
	config, tokenPath := prepareLeaveConfig(t, dir, "secret-node-token")
	preserved := filepath.Join(dir, "webbridge.json")
	if err := os.WriteFile(preserved, []byte(`{"profiles":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	unit := filepath.Join(home, ".config", "systemd", "user", "aru-node.service")
	if err := os.MkdirAll(filepath.Dir(unit), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unit, []byte("unit"), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := &leaveTestRunner{}
	remoteCalled := false
	deps := leaveDeps{
		goos: "linux", home: func() (string, error) { return home, nil }, runner: runner,
		remove: func(gateway, pin, token string) error {
			remoteCalled = true
			if gateway != "https://gateway.test" || pin != "sha256:"+strings.Repeat("a", 64) || token != "secret-node-token" {
				t.Fatalf("remote endpoint args gateway=%q pin=%q token=%q", gateway, pin, token)
			}
			for _, path := range []string{config, tokenPath, unit} {
				if _, err := os.Stat(path); err != nil {
					t.Fatalf("local state removed before remote success: %s: %v", path, err)
				}
			}
			return nil
		},
	}
	var stdout, stderr strings.Builder
	if code := runLeaveWithDeps([]string{"--config", config}, deps, &stdout, &stderr); code != 0 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	if !remoteCalled {
		t.Fatal("remote leave not called")
	}
	if !reflect.DeepEqual(runner.calls, [][]string{{"systemctl", "--user", "disable", "--now", "aru-node.service"}, {"systemctl", "--user", "daemon-reload"}}) {
		t.Fatalf("service argv=%v", runner.calls)
	}
	for _, path := range []string{config, tokenPath, unit} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("node file/service remains %s: %v", path, err)
		}
	}
	if _, err := os.Stat(preserved); err != nil {
		t.Fatalf("non-node data was removed: %v", err)
	}
	if !strings.Contains(stdout.String(), dir) || strings.Contains(stderr.String(), "secret-node-token") {
		t.Fatalf("output missing retained directory or leaks token; stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}

func TestLeaveRemoteRejectionLeavesLocalFilesUntouched(t *testing.T) {
	dir := t.TempDir()
	config, tokenPath := prepareLeaveConfig(t, dir, "node-secret")
	deps := leaveDeps{
		goos: "linux", home: func() (string, error) { return t.TempDir(), nil }, runner: &leaveTestRunner{},
		remove: func(string, string, string) error {
			return proto.NewError(proto.CONFLICT, "active lease held by agent")
		},
	}
	var stdout, stderr strings.Builder
	if code := runLeaveWithDeps([]string{"--config", config}, deps, &stdout, &stderr); code == 0 {
		t.Fatal("remote rejection returned success")
	}
	for _, path := range []string{config, tokenPath} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("remote rejection removed %s: %v", path, err)
		}
	}
	if !strings.Contains(stderr.String(), "CONFLICT: active lease held by agent") {
		t.Fatalf("error not preserved: %q", stderr.String())
	}
}

func TestLeaveUnauthorizedContinuesLocalUninstall(t *testing.T) {
	dir := t.TempDir()
	config, tokenPath := prepareLeaveConfig(t, dir, "revoked-token")
	preserved := filepath.Join(dir, "cua.json")
	if err := os.WriteFile(preserved, []byte(`{"profiles":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	deps := leaveDeps{
		goos: "linux", home: func() (string, error) { return t.TempDir(), nil }, runner: &leaveTestRunner{},
		remove: func(string, string, string) error {
			return proto.NewError(proto.UNAUTHORIZED, "revoked token")
		},
	}
	var stdout, stderr strings.Builder
	if code := runLeaveWithDeps([]string{"--config", config}, deps, &stdout, &stderr); code != 0 {
		t.Fatalf("UNAUTHORIZED exit=%d stderr=%q", code, stderr.String())
	}
	for _, path := range []string{config, tokenPath} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("UNAUTHORIZED did not finish local removal of %s: %v", path, err)
		}
	}
	if _, err := os.Stat(preserved); err != nil {
		t.Fatalf("UNAUTHORIZED removed unrelated data: %v", err)
	}
	if !strings.Contains(stdout.String(), "控制端已吊销该节点令牌，继续本地卸载") {
		t.Fatalf("missing revoked-token continuation notice: %q", stdout.String())
	}
}

func TestLeaveUnreachableRemovesLocalFilesAndPrintsAdminCompensation(t *testing.T) {
	dir := t.TempDir()
	config, tokenPath := prepareLeaveConfig(t, dir, "offline-token")
	deps := leaveDeps{
		goos: "linux", home: func() (string, error) { return t.TempDir(), nil }, runner: &leaveTestRunner{},
		remove: func(string, string, string) error {
			return &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
		},
	}
	var stdout, stderr strings.Builder
	if code := runLeaveWithDeps([]string{"--config", config}, deps, &stdout, &stderr); code == 0 {
		t.Fatal("unreachable gateway returned success")
	}
	for _, path := range []string{config, tokenPath} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("local node file remains %s: %v", path, err)
		}
	}
	for _, want := range []string{"本地已移除，控制端仍待吊销", "aru admin device remove --name device-a", dir} {
		if !strings.Contains(stderr.String(), want) {
			t.Fatalf("stderr=%q missing %q", stderr.String(), want)
		}
	}
}

func TestLeaveLocatesExplicitThenInstalledThenDefaultConfig(t *testing.T) {
	home := t.TempDir()
	installedDir := t.TempDir()
	installedConfig := filepath.Join(installedDir, node.NodeConfigFilename)
	if err := node.WriteNodeConfig(installedDir, node.NodeConfigFile{
		Gateway: "https://gw", GatewayPin: "pin", Device: "installed",
	}, "installed-token"); err != nil {
		t.Fatal(err)
	}
	unit := filepath.Join(home, ".config", "systemd", "user", "aru-node.service")
	if err := os.MkdirAll(filepath.Dir(unit), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unit, []byte("[Service]\nExecStart=\"/aru\" node run --config \""+installedConfig+"\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	deps := leaveDeps{goos: "linux", home: func() (string, error) { return home, nil }}
	explicit := filepath.Join(t.TempDir(), "explicit.json")
	if err := os.WriteFile(explicit, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := leaveLocateConfig(deps, explicit)
	if err != nil || got != explicit {
		t.Fatalf("explicit config=%q err=%v", got, err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	relative, err := filepath.Rel(cwd, explicit)
	if err != nil {
		t.Fatal(err)
	}
	got, err = leaveLocateConfig(deps, relative)
	absolute, absErr := filepath.Abs(relative)
	if err != nil || absErr != nil || got != absolute {
		t.Fatalf("relative explicit config=%q err=%v, want absolute %q (abs err %v)", got, err, absolute, absErr)
	}
	got, err = leaveLocateConfig(deps, "")
	if err != nil || got != installedConfig {
		t.Fatalf("installed config=%q err=%v", got, err)
	}
	if err := os.Remove(unit); err != nil {
		t.Fatal(err)
	}
	xdg := t.TempDir()
	t.Setenv("XDG_DATA_HOME", xdg)
	got, err = leaveLocateConfig(deps, "")
	want := filepath.Join(xdg, "aru", "node", node.NodeConfigFilename)
	if err != nil || got != want {
		t.Fatalf("default config=%q want=%q err=%v", got, want, err)
	}
}

func TestLeaveDoesNotTreatRemoteApplicationErrorsAsUnreachable(t *testing.T) {
	if leaveGatewayUnreachable(proto.NewError(proto.UNAUTHORIZED, "invalid token")) {
		t.Fatal("authorization rejection classified as unreachable")
	}
	if !leaveGatewayUnreachable(&net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}) {
		t.Fatal("connection refusal not classified as unreachable")
	}
}

func TestLeaveConfigLocatorPropagatesInstalledDefinitionFailure(t *testing.T) {
	home := t.TempDir()
	unit := filepath.Join(home, ".config", "systemd", "user", "aru-node.service")
	if err := os.MkdirAll(filepath.Dir(unit), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unit, []byte("broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := leaveLocateConfig(leaveDeps{goos: "linux", home: func() (string, error) { return home, nil }}, "")
	if err == nil || !strings.Contains(err.Error(), "ExecStart") {
		t.Fatalf("malformed service definition err=%v", err)
	}
}

// leaveTestTaskRunner 模拟系统侧任务在册表：/Query 按任务名分流并返回真实
// absent HRESULT；/End /Delete 记录；
// obsolete 使固定名 aru-node 在册（旧安装形状）。
type leaveTestTaskRunner struct {
	calls      [][]string
	failAt     int // 1-based；命中后该次调用返回错误
	failCmd    string
	failQuery  int
	queryCount int
	obsolete   bool
	owned      []byte // 派生名在册时的任务定义（真实 producer 字节）
	ownedSet   bool
	holding    *bool
	deleteHeld *bool
}

func (r *leaveTestTaskRunner) Run(name string, args ...string) ([]byte, error) {
	r.calls = append(r.calls, append([]string{name}, args...))
	if name == "schtasks" && len(args) >= 1 && args[0] == "/Delete" && r.holding != nil && r.deleteHeld != nil {
		held := *r.holding
		*r.deleteHeld = held
	}
	if name == "schtasks" && len(args) >= 1 && args[0] == "/Query" {
		r.queryCount++
		if r.failQuery != 0 && r.queryCount == r.failQuery {
			return nil, errors.New("schtasks: fake query failure")
		}
		if len(args) != 5 || args[3] != "/XML" || args[4] != "/HRESULT" {
			return nil, fmt.Errorf("unexpected schtasks query argv %v; want /Query /TN <task> /XML /HRESULT", args)
		}
		switch {
		case args[2] == "aru-node" && r.obsolete:
			return utf16TaskForTest(`C:\legacy\node.json`), nil
		case r.ownedSet && args[2] != "aru-node":
			return r.owned, nil
		}
		return nil, doctorTaskAbsentError(args[2])
	}
	if r.failCmd != "" && len(args) > 0 && args[0] == r.failCmd {
		return nil, errors.New("schtasks: fake failure")
	}
	if r.failAt == len(r.calls) {
		return nil, errors.New("schtasks: fake failure")
	}
	return nil, nil
}

func (r *leaveTestTaskRunner) saw(sub string) bool {
	for _, c := range r.calls {
		if strings.Contains(strings.Join(c, " "), sub) {
			return true
		}
	}
	return false
}

// Windows leave 编排（#303）：旧版固定名任务在册 → 副作用前 fail loud（连
// 令牌封存都不发生）；正常路径 = 封存 → 远端吊销 → /End → 限时持锁 → 锁内
// 重查 /Delete → 删副本/.leaving/config → release。node.lock 文件保留。
// 改坏顺序、吞错或先删材料后证明退出，本测试变红。
func TestLeaveWindowsSealsTokenThenStopsProvesAndCleans(t *testing.T) {
	if errNodeLockHeld == nil {
		t.Fatal("lock sentinel must exist")
	}
	t.Run("legacy install refuses before any side effect", func(t *testing.T) {
		dir := t.TempDir()
		config, tokenPath := prepareLeaveConfig(t, dir, "secret-node-token")
		runner := &leaveTestTaskRunner{obsolete: true}
		remote := func(gateway, pin, token string) error {
			t.Fatal("remote revoke must not run after legacy refusal")
			return nil
		}
		deps := leaveDeps{goos: "windows", home: func() (string, error) { return dir, nil },
			runner: runner, remove: remote, stopDeadline: time.Millisecond}
		var stderr strings.Builder
		if code := runLeaveWithDeps([]string{"--config", config}, deps, &strings.Builder{}, &stderr); code != 1 {
			t.Fatalf("exit=%d stderr=%s", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "legacy-node-install-detected") {
			t.Fatalf("stderr=%s, want legacy refusal", stderr.String())
		}
		for _, path := range []string{config, tokenPath} {
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("material touched before refusal: %s: %v", path, err)
			}
		}
		if _, err := os.Stat(tokenPath + node.NodeTokenLeavingSuffix); !os.IsNotExist(err) {
			t.Fatalf("token sealed before refusal: %v", err)
		}
	})
	t.Run("seals token, stops task, waits lock, then cleans", func(t *testing.T) {
		dir := t.TempDir()
		config, tokenPath := prepareLeaveConfig(t, dir, "secret-node-token")
		// Windows 生成器校验盘符路径，测试宿主（Linux）的 config 不是盘符
		// 形状；按生成器同款编码（UTF-16LE+BOM）手工构造在册定义，动作
		// --config 必须指向本安装（归属核验会比对）。
		ownedDef := utf16TaskForTest(config)
		taskName, err := windowsLeaveTaskName(config)
		if err != nil {
			t.Fatal(err)
		}
		runner := &leaveTestTaskRunner{owned: ownedDef, ownedSet: true}
		// 数据目录任务副本在册（join 写入）：持锁删除的判据。
		if err := os.WriteFile(filepath.Join(dir, taskName+".task.xml"), ownedDef, 0o600); err != nil {
			t.Fatal(err)
		}
		lockPath := filepath.Join(dir, nodeLockFilename)
		if err := os.WriteFile(lockPath, []byte("lock"), 0o600); err != nil {
			t.Fatal(err)
		}
		lockAcquires := 0
		holding := false
		var deleteHeld bool
		runner.holding = &holding
		runner.deleteHeld = &deleteHeld
		restore := acquireNodeLockWait
		acquireNodeLockWait = func(dataDir string, deadline time.Time) (func() error, error) {
			lockAcquires++
			holding = true
			return func() error { holding = false; return nil }, nil
		}
		t.Cleanup(func() { acquireNodeLockWait = restore })
		remoteSeesSealed := false
		deps := leaveDeps{goos: "windows", home: func() (string, error) { return dir, nil },
			runner: runner,
			remove: func(gateway, pin, token string) error {
				if token != "secret-node-token" {
					t.Fatalf("revoke token=%q, want the pre-seal value", token)
				}
				if _, err := os.Stat(tokenPath + node.NodeTokenLeavingSuffix); err != nil {
					t.Fatalf("remote revoke ran before sealing: %v", err)
				}
				remoteSeesSealed = true
				return nil
			},
			stopDeadline: time.Millisecond}
		var stdout, stderr strings.Builder
		if code := runLeaveWithDeps([]string{"--config", config}, deps, &stdout, &stderr); code != 0 {
			t.Fatalf("exit=%d stderr=%s", code, stderr.String())
		}
		if !remoteSeesSealed || lockAcquires != 1 {
			t.Fatalf("remoteSeesSealed=%v lockAcquires=%d", remoteSeesSealed, lockAcquires)
		}
		for _, want := range []string{
			"/End /TN " + taskName,
			"/Delete /F /TN " + taskName,
		} {
			if !runner.saw(want) {
				t.Fatalf("missing %q in %v", want, runner.calls)
			}
		}
		if !deleteHeld {
			t.Fatal("/Delete issued while lock not held")
		}
		if _, err := os.Stat(lockPath); err != nil {
			t.Fatalf("node.lock removed: %v", err)
		}
		for _, path := range []string{
			config,
			tokenPath + node.NodeTokenLeavingSuffix,
			filepath.Join(filepath.Dir(config), taskName+".task.xml"),
		} {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("material remains after leave: %s: %v", path, err)
			}
		}
	})
	t.Run("lock timeout keeps materials and reports node-still-running", func(t *testing.T) {
		dir := t.TempDir()
		config, tokenPath := prepareLeaveConfig(t, dir, "secret-node-token")
		runner := &leaveTestTaskRunner{}
		restore := acquireNodeLockWait
		acquireNodeLockWait = func(dataDir string, deadline time.Time) (func() error, error) {
			return nil, errNodeLockHeld
		}
		t.Cleanup(func() { acquireNodeLockWait = restore })
		deps := leaveDeps{goos: "windows", home: func() (string, error) { return dir, nil },
			runner: runner, remove: func(string, string, string) error { return nil },
			stopDeadline: time.Millisecond}
		var stderr strings.Builder
		if code := runLeaveWithDeps([]string{"--config", config}, deps, &strings.Builder{}, &stderr); code != 1 {
			t.Fatalf("exit=%d stderr=%s", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), "leave-cleanup-failed") || !strings.Contains(stderr.String(), "node-still-running") {
			t.Fatalf("stderr=%s, want leave-cleanup-failed wrapping node-still-running", stderr.String())
		}
		for _, path := range []string{config, tokenPath + node.NodeTokenLeavingSuffix} {
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("recovery material lost after timeout: %s: %v", path, err)
			}
		}
	})
	t.Run("rerun after interrupted leave reads sealed token", func(t *testing.T) {
		dir := t.TempDir()
		config, tokenPath := prepareLeaveConfig(t, dir, "secret-node-token")
		if err := os.Rename(tokenPath, tokenPath+node.NodeTokenLeavingSuffix); err != nil {
			t.Fatal(err)
		}
		runner := &leaveTestTaskRunner{}
		restore := acquireNodeLockWait
		acquireNodeLockWait = func(dataDir string, deadline time.Time) (func() error, error) {
			return func() error { return nil }, nil
		}
		t.Cleanup(func() { acquireNodeLockWait = restore })
		deps := leaveDeps{goos: "windows", home: func() (string, error) { return dir, nil },
			runner: runner,
			remove: func(gateway, pin, token string) error {
				if token != "secret-node-token" {
					t.Fatalf("rerun revoke token=%q, want the sealed value", token)
				}
				return nil
			},
			stopDeadline: time.Millisecond}
		var stdout, stderr strings.Builder
		if code := runLeaveWithDeps([]string{"--config", config}, deps, &stdout, &stderr); code != 0 {
			t.Fatalf("exit=%d stderr=%s", code, stderr.String())
		}
	})
}

func stubLeaveLock(t *testing.T, releaseErr error) (*bool, *int) {
	t.Helper()
	holding := new(bool)
	acquires := new(int)
	restore := acquireNodeLockWait
	acquireNodeLockWait = func(string, time.Time) (func() error, error) {
		*acquires++
		*holding = true
		return func() error { *holding = false; return releaseErr }, nil
	}
	t.Cleanup(func() { acquireNodeLockWait = restore })
	return holding, acquires
}

func TestLeaveWindowsDeleteFollowsSystemRegistration(t *testing.T) {
	t.Run("registered without copy still deletes task", func(t *testing.T) {
		dir := t.TempDir()
		config, _ := prepareLeaveConfig(t, dir, "secret-node-token")
		taskName, err := windowsLeaveTaskName(config)
		if err != nil {
			t.Fatal(err)
		}
		var deleteHeld bool
		holding, _ := stubLeaveLock(t, nil)
		runner := &leaveTestTaskRunner{owned: utf16TaskForTest(config), ownedSet: true, holding: holding, deleteHeld: &deleteHeld}
		deps := leaveDeps{goos: "windows", home: func() (string, error) { return dir, nil },
			runner: runner, remove: func(string, string, string) error { return nil }, stopDeadline: time.Millisecond}
		var stderr strings.Builder
		if code := runLeaveWithDeps([]string{"--config", config}, deps, &strings.Builder{}, &stderr); code != 0 {
			t.Fatalf("exit=%d stderr=%s", code, stderr.String())
		}
		if !runner.saw("/Delete /F /TN " + taskName) {
			t.Fatalf("missing /Delete in %v", runner.calls)
		}
		if !deleteHeld {
			t.Fatal("/Delete issued while lock not held")
		}
	})
	t.Run("absent with copy only removes copy", func(t *testing.T) {
		dir := t.TempDir()
		config, _ := prepareLeaveConfig(t, dir, "secret-node-token")
		taskName, err := windowsLeaveTaskName(config)
		if err != nil {
			t.Fatal(err)
		}
		xmlPath := filepath.Join(dir, taskName+".task.xml")
		if err := os.WriteFile(xmlPath, utf16TaskForTest(config), 0o600); err != nil {
			t.Fatal(err)
		}
		holding, _ := stubLeaveLock(t, nil)
		var deleteHeld bool
		runner := &leaveTestTaskRunner{holding: holding, deleteHeld: &deleteHeld}
		remote := 0
		deps := leaveDeps{goos: "windows", home: func() (string, error) { return dir, nil },
			runner: runner, remove: func(string, string, string) error { remote++; return nil }, stopDeadline: time.Millisecond}
		var stderr strings.Builder
		if code := runLeaveWithDeps([]string{"--config", config}, deps, &strings.Builder{}, &stderr); code != 0 {
			t.Fatalf("exit=%d stderr=%s", code, stderr.String())
		}
		if runner.saw("/Delete") {
			t.Fatalf("unexpected /Delete in %v", runner.calls)
		}
		if _, err := os.Stat(xmlPath); !os.IsNotExist(err) {
			t.Fatalf("copy remains: %v", err)
		}
		if remote != 1 {
			t.Fatalf("remote calls=%d, want 1", remote)
		}
	})
}

func TestLeaveWindowsMissingTokensStillCleansAndReturnsCompensation(t *testing.T) {
	dir := t.TempDir()
	config, tokenPath := prepareLeaveConfig(t, dir, "secret-node-token")
	if err := os.Remove(tokenPath); err != nil {
		t.Fatal(err)
	}
	taskName, err := windowsLeaveTaskName(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, taskName+".task.xml"), utf16TaskForTest(config), 0o600); err != nil {
		t.Fatal(err)
	}
	stubLeaveLock(t, nil)
	remote := 0
	deps := leaveDeps{goos: "windows", home: func() (string, error) { return dir, nil },
		runner:       &leaveTestTaskRunner{},
		remove:       func(string, string, string) error { remote++; return nil },
		stopDeadline: time.Millisecond}
	var stdout, stderr strings.Builder
	if code := runLeaveWithDeps([]string{"--config", config}, deps, &stdout, &stderr); code != 1 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	if remote != 0 {
		t.Fatalf("remote calls=%d, want 0", remote)
	}
	if _, err := os.Stat(config); !os.IsNotExist(err) {
		t.Fatalf("config remains: %v", err)
	}
	if !strings.Contains(stderr.String(), "本地已移除，控制端仍待吊销") ||
		!strings.Contains(stderr.String(), "aru admin device remove --name device-a") {
		t.Fatalf("stderr=%s, want compensation", stderr.String())
	}
}

func TestLeaveWindowsReleaseErrorIsLeaveCleanupFailed(t *testing.T) {
	dir := t.TempDir()
	config, _ := prepareLeaveConfig(t, dir, "secret-node-token")
	stubLeaveLock(t, errors.New("unlock: handle already closed"))
	deps := leaveDeps{goos: "windows", home: func() (string, error) { return dir, nil },
		runner: &leaveTestTaskRunner{}, remove: func(string, string, string) error { return nil },
		stopDeadline: time.Millisecond}
	var stderr strings.Builder
	if code := runLeaveWithDeps([]string{"--config", config}, deps, &strings.Builder{}, &stderr); code != 1 {
		t.Fatalf("exit=%d stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "leave-cleanup-failed") ||
		!strings.Contains(stderr.String(), "unlock: handle already closed") {
		t.Fatalf("stderr=%s, want leave-cleanup-failed wrapping release error", stderr.String())
	}
}

func TestLeaveWindowsInterruptThenRerunConverges(t *testing.T) {
	type setup struct {
		registered bool
		copy       bool
	}
	run := func(t *testing.T, dir, config string, s setup, failCmd string, onLock func()) int {
		t.Helper()
		runner := &leaveTestTaskRunner{failCmd: failCmd}
		if s.registered {
			runner.owned = utf16TaskForTest(config)
			runner.ownedSet = true
		}
		restore := acquireNodeLockWait
		acquireNodeLockWait = func(string, time.Time) (func() error, error) {
			if onLock != nil {
				onLock()
			}
			return func() error { return nil }, nil
		}
		t.Cleanup(func() { acquireNodeLockWait = restore })
		deps := leaveDeps{goos: "windows", home: func() (string, error) { return dir, nil },
			runner: runner, remove: func(string, string, string) error { return nil },
			stopDeadline: time.Millisecond}
		return runLeaveWithDeps([]string{"--config", config}, deps, &strings.Builder{}, &strings.Builder{})
	}
	t.Run("delete failure keeps materials then rerun succeeds", func(t *testing.T) {
		dir := t.TempDir()
		config, tokenPath := prepareLeaveConfig(t, dir, "secret-node-token")
		taskName, err := windowsLeaveTaskName(config)
		if err != nil {
			t.Fatal(err)
		}
		xmlPath := filepath.Join(dir, taskName+".task.xml")
		if err := os.WriteFile(xmlPath, utf16TaskForTest(config), 0o600); err != nil {
			t.Fatal(err)
		}
		if code := run(t, dir, config, setup{registered: true, copy: true}, "/Delete", nil); code != 1 {
			t.Fatalf("first exit=%d, want 1", code)
		}
		for _, path := range []string{config, tokenPath + node.NodeTokenLeavingSuffix, xmlPath} {
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("material lost after /Delete failure: %s: %v", path, err)
			}
		}
		if code := run(t, dir, config, setup{registered: true, copy: true}, "", nil); code != 0 {
			t.Fatalf("rerun exit=%d, want 0", code)
		}
		for _, path := range []string{config, tokenPath + node.NodeTokenLeavingSuffix, xmlPath} {
			if _, err := os.Stat(path); !os.IsNotExist(err) {
				t.Fatalf("material remains after rerun: %s: %v", path, err)
			}
		}
	})
	t.Run("copy delete failure then rerun removes copy", func(t *testing.T) {
		dir := t.TempDir()
		config, tokenPath := prepareLeaveConfig(t, dir, "secret-node-token")
		taskName, err := windowsLeaveTaskName(config)
		if err != nil {
			t.Fatal(err)
		}
		xmlPath := filepath.Join(dir, taskName+".task.xml")
		if err := os.Mkdir(xmlPath, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(xmlPath, "nested"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if code := run(t, dir, config, setup{registered: false, copy: true}, "", nil); code != 1 {
			t.Fatalf("first exit=%d, want 1", code)
		}
		if _, err := os.Stat(config); err != nil {
			t.Fatalf("config lost after copy failure: %v", err)
		}
		if err := os.Remove(filepath.Join(xmlPath, "nested")); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(xmlPath); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(xmlPath, utf16TaskForTest(config), 0o600); err != nil {
			t.Fatal(err)
		}
		if code := run(t, dir, config, setup{registered: false, copy: true}, "", nil); code != 0 {
			t.Fatalf("rerun exit=%d stderr leftover, want 0", code)
		}
		if _, err := os.Stat(xmlPath); !os.IsNotExist(err) {
			t.Fatalf("copy remains after rerun: %v", err)
		}
		if _, err := os.Stat(tokenPath + node.NodeTokenLeavingSuffix); !os.IsNotExist(err) {
			t.Fatalf(".leaving remains after rerun: %v", err)
		}
	})
	t.Run("leaving dir blocks cleanup then missing tokens rerun compensates", func(t *testing.T) {
		dir := t.TempDir()
		config, tokenPath := prepareLeaveConfig(t, dir, "secret-node-token")
		leaving := tokenPath + node.NodeTokenLeavingSuffix
		if code := run(t, dir, config, setup{}, "", func() {
			if err := os.Remove(leaving); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(leaving, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(leaving, "nested"), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}); code != 1 {
			t.Fatalf("first exit=%d, want 1", code)
		}
		if _, err := os.Stat(config); err != nil {
			t.Fatalf("config lost after .leaving cleanup failure: %v", err)
		}
		if err := os.Remove(filepath.Join(leaving, "nested")); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(leaving); err != nil {
			t.Fatal(err)
		}
		remote := 0
		stubLeaveLock(t, nil)
		deps := leaveDeps{goos: "windows", home: func() (string, error) { return dir, nil },
			runner:       &leaveTestTaskRunner{},
			remove:       func(string, string, string) error { remote++; return nil },
			stopDeadline: time.Millisecond}
		var stderr strings.Builder
		if code := runLeaveWithDeps([]string{"--config", config}, deps, &strings.Builder{}, &stderr); code != 1 {
			t.Fatalf("missing-token rerun exit=%d stderr=%s", code, stderr.String())
		}
		if remote != 0 {
			t.Fatalf("remote calls=%d, want 0", remote)
		}
		if _, err := os.Stat(config); !os.IsNotExist(err) {
			t.Fatalf("config remains after missing-token rerun: %v", err)
		}
		if !strings.Contains(stderr.String(), "aru admin device remove --name device-a") {
			t.Fatalf("stderr=%s, want compensation", stderr.String())
		}
	})
}

// windowsLeaveTaskName 用 node 包的同一派生函数算测试期望，防两处漂移。
func windowsLeaveTaskName(config string) (string, error) { return node.WindowsNodeTaskName(config) }

// utf16TaskForTest 构造动作 --config 指向任意路径的合法任务定义
// （UTF-16LE+BOM，与 WindowsTaskXML 输出同编码），供归属核验解析。
func utf16TaskForTest(config string) []byte {
	arguments := fmt.Sprintf(`--headless "C:\Program Files\aru\aru.exe" node run --config "%s" %s`,
		config, node.TaskRunFlag)
	xml := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <Actions Context="Author">
    <Exec>
      <Command>C:\Windows\System32\conhost.exe</Command>
      <Arguments>%s</Arguments>
    </Exec>
  </Actions>
</Task>
`, xmlEscapeText(arguments))
	units := utf16.Encode([]rune(xml))
	def := make([]byte, 2+2*len(units))
	def[0], def[1] = 0xff, 0xfe
	for i, unit := range units {
		binary.LittleEndian.PutUint16(def[2+2*i:], unit)
	}
	return def
}

// xmlEscapeText 是 XML 元素文本的最小转义（& < >），与 node 包生成器同规则。
func xmlEscapeText(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	return r.Replace(s)
}
