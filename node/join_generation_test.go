package node

// Windows join 的既有测试与共享 fake（原先与通用 node 测试同处
// node_test.go，超过单文件 800 行上限后按职责拆出）：前置零 HTTP、持锁
// 换代窗口、--no-service 手工命令、停旧失败保留材料、collect 后重查、
// 显式 --env-path 旧 token 删除与 release 错误语义。代次发布顺序与失败
// 矩阵在 join_publication_test.go。

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// windowsJoinOwnedTask 构造生成器单层启动形状的 UTF-16LE 任务定义；测试宿主的
// config 是 POSIX 绝对路径，故这里仅将宿主路径代入 producer 形状供归属核验。
func windowsJoinOwnedTask(configPath string) []byte {
	escape := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	arguments := fmt.Sprintf(`--headless "C:\Program Files\aru\aru.exe" node run --config "%s" %s`,
		escape.Replace(configPath), TaskRunFlag)
	xml := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <Actions Context="Author">
    <Exec>
      <Command>C:\Windows\System32\conhost.exe</Command>
      <Arguments>%s</Arguments>
    </Exec>
  </Actions>
</Task>
`, escape.Replace(arguments))
	return encodeWindowsTaskText(xml)
}

type joinLockFake struct {
	holding      bool
	acquireCalls int
	failNth      int
	alwaysHeld   bool
	releaseErr   error
	events       []string
	onAcquire    func(*joinLockFake)
	onRelease    func(*joinLockFake)
}

func (l *joinLockFake) acquire(string, time.Time) (func() error, error) {
	l.acquireCalls++
	if l.alwaysHeld || (l.failNth != 0 && l.acquireCalls == l.failNth) {
		return nil, errNodeLockHeldForTest
	}
	l.holding = true
	l.events = append(l.events, "lock-acquire")
	if l.onAcquire != nil {
		l.onAcquire(l)
	}
	return func() error {
		if l.onRelease != nil {
			l.onRelease(l)
		}
		l.holding = false
		l.events = append(l.events, "lock-release")
		return l.releaseErr
	}, nil
}

func mustWindowsJoinTaskName(t *testing.T, configPath string) string {
	t.Helper()
	name, err := WindowsNodeTaskName(configPath)
	if err != nil {
		t.Fatal(err)
	}
	return name
}

func writeOldJoinMaterials(t *testing.T, dir string) (configPath, tokenPath string, configBytes []byte) {
	t.Helper()
	if err := WriteNodeConfig(dir, NodeConfigFile{
		Gateway: "https://old-gateway.test", GatewayPin: "sha256:" + strings.Repeat("b", 64), Device: "old-dev",
	}, "old-node-token"); err != nil {
		t.Fatal(err)
	}
	configPath = filepath.Join(dir, NodeConfigFilename)
	tokenPath = filepath.Join(dir, NodeTokenFilename)
	raw, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	return configPath, tokenPath, raw
}

func assertNoJoinHTTP(t *testing.T, hits *hitCounter) {
	t.Helper()
	if hits.count("/v1/pair/redeem") != 0 || hits.count("/v1/pair/collect") != 0 {
		t.Fatalf("http redeem=%d collect=%d, want 0/0", hits.count("/v1/pair/redeem"), hits.count("/v1/pair/collect"))
	}
}

func sawSchtasksVerb(runner *windowsXMLRunner, verb string) bool {
	for _, c := range runner.recorded() {
		if len(c) >= 2 && c[1] == verb {
			return true
		}
	}
	return false
}

// I4：默认 join 与 --no-service 的可预见本地拒绝必须在 redeem 前完成，HTTP 为零。
func TestJoinWindowsPreflightZeroHTTP(t *testing.T) {
	for _, tc := range []struct {
		name      string
		noService bool
		wantErr   string
		setup     func(*testing.T, string, *windowsXMLRunner, *joinLockFake)
	}{
		{
			name:    "legacy",
			wantErr: "legacy-node-install-detected",
			setup: func(_ *testing.T, _ string, runner *windowsXMLRunner, _ *joinLockFake) {
				runner.tasks = map[string][]byte{nodeServiceName: []byte("<Task></Task>")}
			},
		},
		{
			name:    "leaving",
			wantErr: "leftover token seal",
			setup: func(t *testing.T, dir string, _ *windowsXMLRunner, _ *joinLockFake) {
				if err := os.WriteFile(filepath.Join(dir, NodeTokenFilename)+NodeTokenLeavingSuffix, []byte("sealed"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:      "no-service derived task",
			noService: true,
			wantErr:   "leave first or omit --no-service",
			setup: func(t *testing.T, dir string, runner *windowsXMLRunner, _ *joinLockFake) {
				cfg := filepath.Join(dir, NodeConfigFilename)
				runner.tasks = map[string][]byte{mustWindowsJoinTaskName(t, cfg): windowsJoinOwnedTask(cfg)}
			},
		},
		{
			name:      "no-service lock held",
			noService: true,
			wantErr:   "node-admission-denied",
			setup: func(_ *testing.T, _ string, _ *windowsXMLRunner, lock *joinLockFake) {
				lock.alwaysHeld = true
			},
		},
		{
			name:    "default join lock held",
			wantErr: "node-admission-denied",
			setup: func(_ *testing.T, _ string, _ *windowsXMLRunner, lock *joinLockFake) {
				lock.alwaysHeld = true
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hits := newHitCounter()
			urlStr, pin := newApprovedJoinServer(t, hits)
			dir := t.TempDir()
			configPath, tokenPath, oldCfg := writeOldJoinMaterials(t, dir)
			runner := &windowsXMLRunner{}
			lock := &joinLockFake{}
			tc.setup(t, dir, runner, lock)
			_, err := Join(JoinOptions{
				Addrs: []string{urlStr}, Pin: pin, PairingID: "p_pre", Secret: "s_pre",
				DeviceName: "pre-dev", Offered: []string{"echo"}, DataDir: dir,
				Platform: "windows", PollInterval: time.Millisecond, PollDeadline: time.Second,
				NoService: tc.noService, Runner: runner, LockAcquire: lock.acquire,
				InstallService: func(ServiceInstallOptions) (*ServiceInstallResult, error) {
					t.Error("install must not run on preflight failure")
					return nil, errors.New("unreachable")
				},
			})
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want %s", err, tc.wantErr)
			}
			if strings.Contains(err.Error(), "join-pairing-consumed") {
				t.Fatalf("preflight wrapped as pairing-consumed: %v", err)
			}
			assertNoJoinHTTP(t, hits)
			if sawSchtasksVerb(runner, "/End") || sawSchtasksVerb(runner, "/Delete") {
				t.Fatalf("preflight issued stop/delete: %v", runner.recorded())
			}
			raw, readErr := os.ReadFile(configPath)
			if readErr != nil || string(raw) != string(oldCfg) {
				t.Fatalf("old config changed: read=%v", readErr)
			}
			if _, statErr := os.Stat(tokenPath); statErr != nil {
				t.Fatalf("old token lost: %v", statErr)
			}
		})
	}
}

// I6 + R3-C：持锁窗口覆盖旧 token/config 删除、新配置写入与定义发布；发布
// 必须在锁内，/Run 必须在 release 之后（顺序细节见 join_publication_test.go）。
func TestJoinWindowsLockWindowCoversRotation(t *testing.T) {
	hits := newHitCounter()
	urlStr, pin := newApprovedJoinServer(t, hits)
	dir := t.TempDir()
	configPath, tokenPath, oldCfg := writeOldJoinMaterials(t, dir)
	taskName := mustWindowsJoinTaskName(t, configPath)
	runner := &windowsXMLRunner{tasks: map[string][]byte{taskName: windowsJoinOwnedTask(configPath)}}
	lock := &joinLockFake{}
	lock.onAcquire = func(l *joinLockFake) {
		raw, readErr := os.ReadFile(configPath)
		if readErr != nil || string(raw) != string(oldCfg) {
			t.Errorf("acquire saw mutated config: read=%v", readErr)
		}
	}
	lock.onRelease = func(l *joinLockFake) {
		raw, readErr := os.ReadFile(tokenPath)
		if readErr != nil || strings.TrimSpace(string(raw)) != "tok-svc" {
			t.Errorf("release token = %q read=%v, want tok-svc while held", raw, readErr)
		}
		cfg, readErr := os.ReadFile(configPath)
		if readErr != nil || !strings.Contains(string(cfg), urlStr) {
			t.Errorf("release config missing new gateway: read=%v", readErr)
		}
		if !l.holding {
			t.Error("release ran after holding was cleared")
		}
	}
	publishHeld := false
	installCalled := false
	res, err := Join(JoinOptions{
		Addrs: []string{urlStr}, Pin: pin, PairingID: "p_lockwin", Secret: "s_lockwin",
		DeviceName: "lock-dev", Offered: []string{"echo"}, DataDir: dir,
		Platform: "windows", PollInterval: time.Millisecond, PollDeadline: time.Second,
		Runner: runner, LockAcquire: lock.acquire,
		PublishWindowsTask: func(ServiceInstallOptions, *WindowsTaskOwnership) (*ServiceInstallResult, bool, error) {
			publishHeld = lock.holding
			return &ServiceInstallResult{DefinitionPath: filepath.Join(dir, "task.xml"), Status: ServiceInstalled}, true, nil
		},
		InstallService: func(ServiceInstallOptions) (*ServiceInstallResult, error) {
			installCalled = true
			return nil, errors.New("windows join must publish inside the lock instead of installing after it")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if hits.count("/v1/pair/redeem") != 1 || hits.count("/v1/pair/collect") != 1 {
		t.Fatalf("http redeem=%d collect=%d, want 1/1", hits.count("/v1/pair/redeem"), hits.count("/v1/pair/collect"))
	}
	if !publishHeld {
		t.Fatal("publication ran outside the byte 0 lock window")
	}
	if installCalled {
		t.Fatal("generic install tail ran for the default Windows join")
	}
	if lock.acquireCalls != 1 {
		t.Fatalf("acquireCalls=%d, want 1 (owned task skips J1 probe)", lock.acquireCalls)
	}
	if got := countSchtasksVerb(runner, "/End"); got != 2 {
		t.Fatalf("/End calls = %d, want first stop plus second stop after publication: %v", got, runner.recorded())
	}
	if !sawSchtasksVerb(runner, "/Run") {
		t.Fatalf("missing /Run after release: %v", runner.recorded())
	}
	newCfg, readErr := ReadNodeConfig(configPath)
	if readErr != nil || newCfg.Device != "dev-svc" || newCfg.Gateway != urlStr {
		t.Fatalf("new config = %+v read=%v", newCfg, readErr)
	}
	_ = res
}

func TestJoinWindowsNoServicePrintsManualCommandWithoutStopping(t *testing.T) {
	hits := newHitCounter()
	urlStr, pin := newApprovedJoinServer(t, hits)
	dir := t.TempDir()
	runner := &windowsXMLRunner{}
	lock := &joinLockFake{}
	installCalled := false
	var out strings.Builder
	_, err := Join(JoinOptions{
		Addrs: []string{urlStr}, Pin: pin, PairingID: "p_ns_win", Secret: "s_ns_win",
		DeviceName: "ns-dev", Offered: []string{"echo"}, DataDir: dir,
		Platform: "windows", PollInterval: time.Millisecond, PollDeadline: time.Second,
		Out: &out, NoService: true, Runner: runner, LockAcquire: lock.acquire,
		InstallService: func(ServiceInstallOptions) (*ServiceInstallResult, error) {
			installCalled = true
			return nil, errors.New("must not install")
		},
		PublishWindowsTask: func(ServiceInstallOptions, *WindowsTaskOwnership) (*ServiceInstallResult, bool, error) {
			installCalled = true
			return nil, false, errors.New("must not publish")
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if installCalled {
		t.Fatal("install or publication called for --no-service")
	}
	for _, verb := range []string{"/Create", "/End", "/Delete", "/Run"} {
		if sawSchtasksVerb(runner, verb) {
			t.Fatalf("no-service issued %s: %v", verb, runner.recorded())
		}
	}
	if lock.acquireCalls != 3 {
		t.Fatalf("acquireCalls=%d, want J1 probe + J3 probe + hold", lock.acquireCalls)
	}
	if lock.holding {
		t.Fatal("lock still held after join")
	}
	if !strings.Contains(out.String(), "aru node run --config "+filepath.Join(dir, NodeConfigFilename)) {
		t.Fatalf("missing manual command:\n%s", out.String())
	}
	if hits.count("/v1/pair/redeem") != 1 || hits.count("/v1/pair/collect") != 1 {
		t.Fatalf("http redeem=%d collect=%d, want 1/1", hits.count("/v1/pair/redeem"), hits.count("/v1/pair/collect"))
	}
}

func TestJoinWindowsStopFailureAfterCollectKeepsOldMaterials(t *testing.T) {
	hits := newHitCounter()
	urlStr, pin := newApprovedJoinServer(t, hits)
	dir := t.TempDir()
	configPath, tokenPath, oldCfg := writeOldJoinMaterials(t, dir)
	taskName := mustWindowsJoinTaskName(t, configPath)
	runner := &windowsXMLRunner{tasks: map[string][]byte{taskName: windowsJoinOwnedTask(configPath)}}
	lock := &joinLockFake{failNth: 1}
	_, err := Join(JoinOptions{
		Addrs: []string{urlStr}, Pin: pin, PairingID: "p_stopfail", Secret: "s_stopfail",
		DeviceName: "stop-dev", Offered: []string{"echo"}, DataDir: dir,
		Platform: "windows", PollInterval: time.Millisecond, PollDeadline: time.Second,
		Runner: runner, LockAcquire: lock.acquire,
		InstallService: func(ServiceInstallOptions) (*ServiceInstallResult, error) {
			t.Error("install must not run after stop-old failure")
			return nil, errors.New("unreachable")
		},
		PublishWindowsTask: func(ServiceInstallOptions, *WindowsTaskOwnership) (*ServiceInstallResult, bool, error) {
			t.Error("publication must not run after stop-old failure")
			return nil, false, errors.New("unreachable")
		},
	})
	if err == nil || !strings.Contains(err.Error(), "join-pairing-consumed") || !strings.Contains(err.Error(), "node-still-running") {
		t.Fatalf("err = %v, want join-pairing-consumed node-still-running", err)
	}
	if hits.count("/v1/pair/redeem") != 1 || hits.count("/v1/pair/collect") != 1 {
		t.Fatalf("http redeem=%d collect=%d, want 1/1", hits.count("/v1/pair/redeem"), hits.count("/v1/pair/collect"))
	}
	raw, readErr := os.ReadFile(configPath)
	if readErr != nil || string(raw) != string(oldCfg) {
		t.Fatalf("old config damaged: read=%v", readErr)
	}
	if _, statErr := os.Stat(tokenPath); statErr != nil {
		t.Fatalf("old token lost: %v", statErr)
	}
}

func TestJoinWindowsJ3RejectsServiceAppearingDuringCollect(t *testing.T) {
	hits := newHitCounter()
	urlStr, pin := newApprovedJoinServer(t, hits)
	dir := t.TempDir()
	configPath := filepath.Join(dir, NodeConfigFilename)
	runner := &delayedTaskRunner{after: 2, addName: mustWindowsJoinTaskName(t, configPath), addDef: windowsJoinOwnedTask(configPath)}
	lock := &joinLockFake{}
	_, err := Join(JoinOptions{
		Addrs: []string{urlStr}, Pin: pin, PairingID: "p_j3", Secret: "s_j3",
		DeviceName: "j3-dev", Offered: []string{"echo"}, DataDir: dir,
		Platform: "windows", PollInterval: time.Millisecond, PollDeadline: time.Second,
		NoService: true, Runner: runner, LockAcquire: lock.acquire,
		PublishWindowsTask: func(ServiceInstallOptions, *WindowsTaskOwnership) (*ServiceInstallResult, bool, error) {
			t.Error("publication must not run for --no-service")
			return nil, false, errors.New("unreachable")
		},
	})
	if err == nil || !strings.Contains(err.Error(), "join-pairing-consumed") || !strings.Contains(err.Error(), "leave first or omit --no-service") {
		t.Fatalf("err = %v, want pairing-consumed no-service conflict", err)
	}
	if hits.count("/v1/pair/redeem") != 1 || hits.count("/v1/pair/collect") != 1 {
		t.Fatalf("http redeem=%d collect=%d, want 1/1", hits.count("/v1/pair/redeem"), hits.count("/v1/pair/collect"))
	}
	if sawSchtasksVerb(&runner.windowsXMLRunner, "/End") {
		t.Fatalf("no-service /End after J3: %v", runner.recorded())
	}
}

func TestJoinWindowsDeletesCustomTokenFileWithEnvPathSet(t *testing.T) {
	hits := newHitCounter()
	urlStr, pin := newApprovedJoinServer(t, hits)
	dir := t.TempDir()
	customToken := filepath.Join(dir, "custom.token")
	if err := WriteNodeConfig(dir, NodeConfigFile{
		Gateway: "https://old-gateway.test", GatewayPin: "sha256:" + strings.Repeat("b", 64),
		Device: "old-dev", TokenFile: customToken,
	}, "old-custom-token"); err != nil {
		t.Fatal(err)
	}
	envPath := t.TempDir()
	lock := &joinLockFake{}
	_, err := Join(JoinOptions{
		Addrs: []string{urlStr}, Pin: pin, PairingID: "p_envtok", Secret: "s_envtok",
		DeviceName: "env-dev", Offered: []string{"echo"}, DataDir: dir,
		Platform: "windows", PollInterval: time.Millisecond, PollDeadline: time.Second,
		EnvPath: envPath, EnvPathSet: true, NoService: true,
		Runner: &windowsXMLRunner{}, LockAcquire: lock.acquire,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, statErr := os.Stat(customToken); !os.IsNotExist(statErr) {
		t.Fatalf("custom token still present: %v", statErr)
	}
	raw, readErr := os.ReadFile(filepath.Join(dir, NodeTokenFilename))
	if readErr != nil || strings.TrimSpace(string(raw)) != "tok-svc" {
		t.Fatalf("new token = %q read=%v", raw, readErr)
	}
	cfg, err := ReadNodeConfig(filepath.Join(dir, NodeConfigFilename))
	if err != nil || cfg.Path != envPath {
		t.Fatalf("cfg.Path = %q err=%v, want explicit %q", cfg.Path, err, envPath)
	}
}

func TestJoinWindowsReleaseErrorReturnsResultWithoutPairingConsumed(t *testing.T) {
	hits := newHitCounter()
	urlStr, pin := newApprovedJoinServer(t, hits)
	dir := t.TempDir()
	configPath, _, _ := writeOldJoinMaterials(t, dir)
	taskName := mustWindowsJoinTaskName(t, configPath)
	runner := &windowsXMLRunner{tasks: map[string][]byte{taskName: windowsJoinOwnedTask(configPath)}}
	lock := &joinLockFake{releaseErr: errors.New("unlock failed")}
	published := false
	res, err := Join(JoinOptions{
		Addrs: []string{urlStr}, Pin: pin, PairingID: "p_rel", Secret: "s_rel",
		DeviceName: "rel-dev", Offered: []string{"echo"}, DataDir: dir,
		Platform: "windows", PollInterval: time.Millisecond, PollDeadline: time.Second,
		Runner:      runner,
		LockAcquire: lock.acquire,
		PublishWindowsTask: func(ServiceInstallOptions, *WindowsTaskOwnership) (*ServiceInstallResult, bool, error) {
			published = true
			return &ServiceInstallResult{DefinitionPath: filepath.Join(dir, "task.xml"), Status: ServiceInstalled}, true, nil
		},
	})
	if err == nil || !strings.Contains(err.Error(), "node.lock release failed") || strings.Contains(err.Error(), "join-pairing-consumed") {
		t.Fatalf("err = %v, want release failure without pairing-consumed", err)
	}
	if res == nil || res.ConfigPath != configPath {
		t.Fatalf("result = %+v, want config already written", res)
	}
	if !published {
		t.Fatal("definition publication must precede the config write")
	}
	if sawSchtasksVerb(runner, "/Run") {
		t.Fatalf("/Run after failed release: %v", runner.recorded())
	}
	cfg, readErr := ReadNodeConfig(configPath)
	if readErr != nil || cfg.Device != "dev-svc" {
		t.Fatalf("new config missing after release error: %+v read=%v", cfg, readErr)
	}
}

type delayedTaskRunner struct {
	windowsXMLRunner
	queries int
	after   int
	addName string
	addDef  []byte
}

func (r *delayedTaskRunner) Run(name string, args ...string) ([]byte, error) {
	out, err := r.windowsXMLRunner.Run(name, args...)
	if name == "schtasks" && len(args) > 0 && args[0] == "/Query" {
		r.queries++
		if r.queries == r.after && r.addName != "" {
			if r.tasks == nil {
				r.tasks = map[string][]byte{}
			}
			r.tasks[r.addName] = r.addDef
		}
	}
	return out, err
}
