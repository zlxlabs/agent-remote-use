package node

// Windows join 的代次发布顺序（R3-C）：发布定义 → 原任务在册时二次 /End →
// 写凭据 → 释放字节 0 → 显式 /Run，以及两处 .leaving 在兑换前、collect 后与
// 写前的拒绝。顺序断言靠共享时间线（lock 事件 + schtasks argv）与「调用瞬间
// 磁盘上是什么」两个维度，不靠最终文件状态——最终状态对换序不敏感。
//
// 只在 fake runner 上证明顺序：二次 /End 的真实调度器效果仍待真机 P-END。

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// publicationTimeline 记录 lock 事件与 schtasks 调用的相对顺序；join 在单
// goroutine 内推进，但仍加锁以防 hook 顺序依赖。
type publicationTimeline struct {
	mu     sync.Mutex
	events []string
}

func (t *publicationTimeline) add(event string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.events = append(t.events, event)
}

func (t *publicationTimeline) snapshot() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]string{}, t.events...)
}

func (t *publicationTimeline) count(event string) int {
	n := 0
	for _, e := range t.snapshot() {
		if e == event {
			n++
		}
	}
	return n
}

func (t *publicationTimeline) first(event string) int {
	for i, e := range t.snapshot() {
		if e == event {
			return i
		}
	}
	return -1
}

func (t *publicationTimeline) last(event string) int {
	last := -1
	for i, e := range t.snapshot() {
		if e == event {
			last = i
		}
	}
	return last
}

// timelineRunner 把每次 schtasks 调用写进共享时间线，并允许在调用瞬间检查
// 磁盘状态（onCall）。
type timelineRunner struct {
	windowsXMLRunner
	timeline *publicationTimeline
	onCall   func(verb string)
}

func (r *timelineRunner) Run(name string, args ...string) ([]byte, error) {
	if name == "schtasks" && len(args) > 0 {
		r.timeline.add("schtasks " + args[0])
		if r.onCall != nil {
			r.onCall(args[0])
		}
	}
	return r.windowsXMLRunner.Run(name, args...)
}

// verbFailRunner 在指定 verb 的第 nth 次调用上失败（argv 照常记录），把失败
// 注入到精确步骤；其余调用转发给 windowsXMLRunner。
type verbFailRunner struct {
	windowsXMLRunner
	verb    string
	nth     int
	seen    int
	failErr error
}

func (r *verbFailRunner) Run(name string, args ...string) ([]byte, error) {
	if name == "schtasks" && len(args) > 0 && args[0] == r.verb {
		r.seen++
		if r.seen == r.nth {
			_, _ = r.windowsXMLRunner.Run(name, args...)
			return nil, r.failErr
		}
	}
	return r.windowsXMLRunner.Run(name, args...)
}

func countSchtasksVerb(runner *windowsXMLRunner, verb string) int {
	n := 0
	for _, c := range runner.recorded() {
		if len(c) >= 2 && c[0] == "schtasks" && c[1] == verb {
			n++
		}
	}
	return n
}

// registeredJoinTasks 模拟「派生任务已在本机安装并归属本 config」的系统侧状态。
func registeredJoinTasks(t *testing.T, configPath string) map[string][]byte {
	t.Helper()
	return map[string][]byte{mustWindowsJoinTaskName(t, configPath): windowsJoinOwnedTask(configPath)}
}

func registeredJoinRunner(t *testing.T, configPath string) *windowsXMLRunner {
	t.Helper()
	return &windowsXMLRunner{tasks: registeredJoinTasks(t, configPath)}
}

// newVerbFailRunner 构造「第 nth 次 verb 调用失败」的 runner；直接给嵌入字段
// 赋值，不复制含 mutex 的结构体。
func newVerbFailRunner(t *testing.T, configPath, verb string, nth int, failErr error) *verbFailRunner {
	t.Helper()
	r := &verbFailRunner{verb: verb, nth: nth, failErr: failErr}
	r.tasks = registeredJoinTasks(t, configPath)
	return r
}

// 发布函数从不 /Run：允许 unchanged 的公开安装路径负责启动，join 换代一律
// 显式 /Create（allowUnchanged=false），首装无 /F、在册才 /F。改坏拆分（发布
// 里顺手 /Run、join 复用 unchanged 快速路径、/F 无条件加）本测试变红。
func TestPublishWindowsNodeTaskNeverRuns(t *testing.T) {
	for _, tc := range []struct {
		name           string
		registered     bool
		registeredSpec func(ServiceSpec) ServiceSpec
		sidecar        func(def []byte) []byte
		allowUnchanged bool
		restart        bool
		wantStatus     string
		wantCreate     []string
		wantCreated    bool
		wantLaunch     bool
	}{
		{
			name:        "fresh install creates without force",
			wantStatus:  ServiceInstalled,
			wantCreate:  []string{"schtasks", "/Create"},
			wantCreated: true,
			wantLaunch:  true,
		},
		{
			name:       "registered task is replaced with force",
			registered: true,
			registeredSpec: func(spec ServiceSpec) ServiceSpec {
				// 同 config（同派生任务名）但动作漂移：归属核验通过，仍是 /F 替换。
				spec.ArUPath = `C:\stale\aru.exe`
				return spec
			},
			sidecar:     func([]byte) []byte { return []byte("<stale definition/>\n") },
			wantStatus:  ServiceReplaced,
			wantCreate:  []string{"schtasks", "/Create", "/F"},
			wantCreated: true,
			wantLaunch:  true,
		},
		{
			name:        "join style publication forces create even when definition matches",
			registered:  true,
			sidecar:     func(def []byte) []byte { return def },
			wantStatus:  ServiceReplaced,
			wantCreate:  []string{"schtasks", "/Create", "/F"},
			wantCreated: true,
			wantLaunch:  true,
		},
		{
			name:           "install style unchanged path only reports launch",
			registered:     true,
			sidecar:        func(def []byte) []byte { return def },
			allowUnchanged: true,
			restart:        true,
			wantStatus:     ServiceUnchanged,
			wantLaunch:     true,
		},
		{
			name:           "install style unchanged without restart does not launch",
			registered:     true,
			sidecar:        func(def []byte) []byte { return def },
			allowUnchanged: true,
			wantStatus:     ServiceUnchanged,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec, dir := hostSpec(t, `C:\Program Files\aru\aru.exe`, `C:\Users\alice\AppData\Local\aru\node\node.json`)
			def, err := WindowsTaskXML(spec)
			if err != nil {
				t.Fatal(err)
			}
			taskName, err := WindowsNodeTaskName(spec.ConfigPath)
			if err != nil {
				t.Fatal(err)
			}
			runner := &windowsXMLRunner{}
			if tc.registered {
				registered := def
				if tc.registeredSpec != nil {
					registered, err = WindowsTaskXML(tc.registeredSpec(spec))
					if err != nil {
						t.Fatal(err)
					}
				}
				runner.tasks = map[string][]byte{taskName: registered}
			}
			if tc.sidecar != nil {
				path := filepath.Join(dir, taskName+".task.xml")
				if err := os.WriteFile(path, tc.sidecar(def), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			res, state, err := publishWindowsNodeTask(ServiceInstallOptions{
				ArUPath: spec.ArUPath, ConfigPath: spec.ConfigPath, DataDir: dir,
				Goos: "windows", Runner: runner, User: spec.User, Restart: tc.restart,
			}, tc.allowUnchanged, nil)
			if err != nil {
				t.Fatal(err)
			}
			if res.Status != tc.wantStatus || state.Created != tc.wantCreated || state.Launch != tc.wantLaunch {
				t.Fatalf("res=%+v state=%+v, want status %s created %v launch %v",
					res, state, tc.wantStatus, tc.wantCreated, tc.wantLaunch)
			}
			if state.TaskName != taskName {
				t.Fatalf("state.TaskName = %q, want %q", state.TaskName, taskName)
			}
			if got := countSchtasksVerb(runner, "/Run"); got != 0 {
				t.Fatalf("publish issued %d /Run calls; publication must never start the task", got)
			}
			if tc.wantCreate == nil {
				if got := countSchtasksVerb(runner, "/Create"); got != 0 {
					t.Fatalf("unchanged path issued %d /Create calls", got)
				}
				return
			}
			calls := runner.recorded()
			last := calls[len(calls)-1]
			if strings.Join(append([]string{}, last[:len(tc.wantCreate)]...), " ") != strings.Join(tc.wantCreate, " ") {
				t.Fatalf("last call = %v, want prefix %v", last, tc.wantCreate)
			}
		})
	}
}

// 发布顺序：首次 /End 在取锁前，发布定义在持锁窗口内且此刻旧凭据已删、
// 新凭据未写，二次 /End 在发布之后，写凭据在二次 /End 之后且 release 之前，
// /Run 只在 release 之后且恰好一次。交换 Write 与 Create、把 /Run 提前到
// release 前都会让本测试变红。
func TestJoinWindowsPublicationOrder(t *testing.T) {
	hits := newHitCounter()
	urlStr, pin := newApprovedJoinServer(t, hits)
	dir := t.TempDir()
	configPath, tokenPath, _ := writeOldJoinMaterials(t, dir)
	taskName := mustWindowsJoinTaskName(t, configPath)
	timeline := &publicationTimeline{}
	lock := &joinLockFake{}
	ends := 0
	publishCalls := 0
	runner := &timelineRunner{timeline: timeline}
	runner.tasks = registeredJoinTasks(t, configPath)
	runner.onCall = func(verb string) {
		switch verb {
		case "/End":
			ends++
			if ends == 2 {
				// 二次 /End 必须在写新凭据之前。
				if _, err := os.Stat(configPath); !os.IsNotExist(err) {
					t.Errorf("second /End saw the node config already written: %v", err)
				}
				if _, err := os.Stat(tokenPath); !os.IsNotExist(err) {
					t.Errorf("second /End saw the node token already written: %v", err)
				}
			}
		case "/Run":
			if lock.holding {
				t.Error("/Run ran while byte 0 was still held")
			}
			if _, err := os.Stat(configPath); err != nil {
				t.Errorf("/Run ran before the new config was written: %v", err)
			}
		}
	}
	lock.onAcquire = func(*joinLockFake) { timeline.add("lock-acquire") }
	lock.onRelease = func(*joinLockFake) {
		timeline.add("lock-release")
		// 写凭据必须在 release 之前：此刻磁盘上已是新代。
		cfg, err := ReadNodeConfig(configPath)
		if err != nil {
			t.Errorf("release saw no new config: %v", err)
		} else if cfg.Gateway != urlStr || cfg.Device != "dev-svc" {
			t.Errorf("release saw %+v, want the newly written generation", cfg)
		}
		raw, err := os.ReadFile(tokenPath)
		if err != nil || strings.TrimSpace(string(raw)) != "tok-svc" {
			t.Errorf("release token = %q err=%v, want tok-svc", raw, err)
		}
	}
	publish := func(so ServiceInstallOptions, locked *WindowsTaskOwnership) (*ServiceInstallResult, bool, error) {
		publishCalls++
		if !lock.holding {
			t.Error("publish ran outside the node lock window")
		}
		if so.ConfigPath != configPath || so.DataDir != dir {
			t.Errorf("publish options = %+v, want config %q data dir %q", so, configPath, dir)
		}
		// 发布必须在写凭据之前：此刻旧 token/config 已删、新凭据还没写。
		if _, err := os.Stat(configPath); !os.IsNotExist(err) {
			t.Errorf("publish saw the node config already written: %v", err)
		}
		if _, err := os.Stat(tokenPath); !os.IsNotExist(err) {
			t.Errorf("publish saw the node token already written: %v", err)
		}
		timeline.add("publish")
		return &ServiceInstallResult{DefinitionPath: filepath.Join(dir, taskName+".task.xml"), Status: ServiceInstalled}, true, nil
	}
	res, err := Join(JoinOptions{
		Addrs: []string{urlStr}, Pin: pin, PairingID: "p_puborder", Secret: "s_puborder",
		DeviceName: "pub-dev", Offered: []string{"echo"}, DataDir: dir,
		Platform: "windows", PollInterval: time.Millisecond, PollDeadline: time.Second,
		Runner: runner, LockAcquire: lock.acquire, PublishWindowsTask: publish,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res == nil || res.ConfigPath != configPath {
		t.Fatalf("result = %+v, want config %s", res, configPath)
	}
	if publishCalls != 1 {
		t.Fatalf("publish calls = %d, want 1", publishCalls)
	}
	if ends != 2 {
		t.Fatalf("/End calls = %d, want first stop + second stop after publication", ends)
	}
	if got := countSchtasksVerb(&runner.windowsXMLRunner, "/Run"); got != 1 {
		t.Fatalf("/Run calls = %d, want exactly one after release", got)
	}
	if got := timeline.count("lock-release"); got != 1 {
		t.Fatalf("lock-release events = %d, want 1", got)
	}
	for _, want := range [][2]string{
		{"schtasks /End", "lock-acquire"},
		{"lock-acquire", "publish"},
		{"publish", "schtasks /Run"},
		{"lock-release", "schtasks /Run"},
	} {
		from, to := timeline.first(want[0]), timeline.first(want[1])
		if from < 0 || to < 0 || from >= to {
			t.Fatalf("timeline %v violates order %q before %q", timeline.snapshot(), want[0], want[1])
		}
	}
	if lastEnd := timeline.last("schtasks /End"); lastEnd <= timeline.first("publish") {
		t.Fatalf("timeline %v: second /End must follow publication", timeline.snapshot())
	}
	if hits.count("/v1/pair/redeem") != 1 || hits.count("/v1/pair/collect") != 1 {
		t.Fatalf("http redeem=%d collect=%d, want 1/1", hits.count("/v1/pair/redeem"), hits.count("/v1/pair/collect"))
	}
}

// 发布失败（/Create 未生效）：不写新凭据、不 /Run、不补二次 /End，错误按
// pairing-consumed 上抛。
func TestJoinWindowsPublishFailureKeepsNoNewConfig(t *testing.T) {
	hits := newHitCounter()
	urlStr, pin := newApprovedJoinServer(t, hits)
	dir := t.TempDir()
	configPath, tokenPath, _ := writeOldJoinMaterials(t, dir)
	runner := registeredJoinRunner(t, configPath)
	lock := &joinLockFake{}
	_, err := Join(JoinOptions{
		Addrs: []string{urlStr}, Pin: pin, PairingID: "p_pubfail", Secret: "s_pubfail",
		DeviceName: "pubfail-dev", Offered: []string{"echo"}, DataDir: dir,
		Platform: "windows", PollInterval: time.Millisecond, PollDeadline: time.Second,
		Runner: runner, LockAcquire: lock.acquire,
		PublishWindowsTask: func(ServiceInstallOptions, *WindowsTaskOwnership) (*ServiceInstallResult, bool, error) {
			return nil, false, errors.New("publish failed before create")
		},
	})
	if err == nil || !strings.Contains(err.Error(), "join-pairing-consumed") || !strings.Contains(err.Error(), "publish failed before create") {
		t.Fatalf("err = %v, want pairing-consumed publish failure", err)
	}
	if got := countSchtasksVerb(runner, "/End"); got != 1 {
		t.Fatalf("/End calls = %d, want only the first stop when /Create never succeeded", got)
	}
	if got := countSchtasksVerb(runner, "/Run"); got != 0 {
		t.Fatalf("/Run calls = %d, want 0", got)
	}
	if _, statErr := os.Stat(configPath); !os.IsNotExist(statErr) {
		t.Fatalf("new config written after publish failure: %v", statErr)
	}
	if _, statErr := os.Stat(tokenPath); !os.IsNotExist(statErr) {
		t.Fatalf("new token written after publish failure: %v", statErr)
	}
	if lock.holding {
		t.Fatal("byte 0 still held after publish failure")
	}
}

// /Create 已生效但 sidecar 提交失败：原任务在册时仍必须完成二次 /End，并以
// errors.Join 保留两种错误；不得写凭据、不得 /Run。
func TestJoinWindowsPublishFailureAfterCreateStillStopsOldTask(t *testing.T) {
	hits := newHitCounter()
	urlStr, pin := newApprovedJoinServer(t, hits)
	dir := t.TempDir()
	configPath, tokenPath, _ := writeOldJoinMaterials(t, dir)
	runner := registeredJoinRunner(t, configPath)
	lock := &joinLockFake{}
	_, err := Join(JoinOptions{
		Addrs: []string{urlStr}, Pin: pin, PairingID: "p_pubsidecar", Secret: "s_pubsidecar",
		DeviceName: "sidecar-dev", Offered: []string{"echo"}, DataDir: dir,
		Platform: "windows", PollInterval: time.Millisecond, PollDeadline: time.Second,
		Runner: runner, LockAcquire: lock.acquire,
		PublishWindowsTask: func(ServiceInstallOptions, *WindowsTaskOwnership) (*ServiceInstallResult, bool, error) {
			return nil, true, errors.New("commit scheduled task definition: sidecar rename failed")
		},
	})
	if err == nil || !strings.Contains(err.Error(), "sidecar rename failed") || !strings.Contains(err.Error(), "join-pairing-consumed") {
		t.Fatalf("err = %v, want joined sidecar + pairing-consumed failure", err)
	}
	if got := countSchtasksVerb(runner, "/End"); got != 2 {
		t.Fatalf("/End calls = %d, want first stop plus the compensating second stop", got)
	}
	if got := countSchtasksVerb(runner, "/Run"); got != 0 {
		t.Fatalf("/Run calls = %d, want 0 after failed publication", got)
	}
	if _, statErr := os.Stat(configPath); !os.IsNotExist(statErr) {
		t.Fatalf("config written after failed sidecar commit: %v", statErr)
	}
	if _, statErr := os.Stat(tokenPath); !os.IsNotExist(statErr) {
		t.Fatalf("token written after failed sidecar commit: %v", statErr)
	}
}

// 二次 /End 失败：不写凭据、不 /Run，错误按 pairing-consumed 上抛。
func TestJoinWindowsSecondEndFailureDoesNotWrite(t *testing.T) {
	hits := newHitCounter()
	urlStr, pin := newApprovedJoinServer(t, hits)
	dir := t.TempDir()
	configPath, tokenPath, _ := writeOldJoinMaterials(t, dir)
	runner := newVerbFailRunner(t, configPath, "/End", 2, errors.New("schtasks: fake second end failure"))
	lock := &joinLockFake{}
	_, err := Join(JoinOptions{
		Addrs: []string{urlStr}, Pin: pin, PairingID: "p_endfail", Secret: "s_endfail",
		DeviceName: "endfail-dev", Offered: []string{"echo"}, DataDir: dir,
		Platform: "windows", PollInterval: time.Millisecond, PollDeadline: time.Second,
		Runner: runner, LockAcquire: lock.acquire,
		PublishWindowsTask: func(ServiceInstallOptions, *WindowsTaskOwnership) (*ServiceInstallResult, bool, error) {
			return &ServiceInstallResult{DefinitionPath: filepath.Join(dir, "task.xml"), Status: ServiceInstalled}, true, nil
		},
	})
	if err == nil || !strings.Contains(err.Error(), "join-pairing-consumed") || !strings.Contains(err.Error(), "fake second end failure") {
		t.Fatalf("err = %v, want pairing-consumed second /End failure", err)
	}
	if got := countSchtasksVerb(&runner.windowsXMLRunner, "/Run"); got != 0 {
		t.Fatalf("/Run calls = %d, want 0 after second /End failure", got)
	}
	if _, statErr := os.Stat(configPath); !os.IsNotExist(statErr) {
		t.Fatalf("config written after second /End failure: %v", statErr)
	}
	if _, statErr := os.Stat(tokenPath); !os.IsNotExist(statErr) {
		t.Fatalf("token written after second /End failure: %v", statErr)
	}
	if lock.holding {
		t.Fatal("byte 0 still held after second /End failure")
	}
}

// 写配置失败：不 /Run，错误按 pairing-consumed 上抛。用 <data-dir>/node.token
// 是非空目录让 WriteNodeConfig 的令牌写入必然失败（docker 里 root 绕不过）。
func TestJoinWindowsWriteFailureDoesNotRun(t *testing.T) {
	hits := newHitCounter()
	urlStr, pin := newApprovedJoinServer(t, hits)
	dir := t.TempDir()
	configPath := filepath.Join(dir, NodeConfigFilename)
	if err := os.WriteFile(configPath, []byte(`{"gateway":"https://old-gateway.test","gateway_pin":"sha256:`+strings.Repeat("b", 64)+`","device":"old-dev"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	tokenDir := filepath.Join(dir, NodeTokenFilename)
	if err := os.MkdirAll(tokenDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tokenDir, "blocker"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := registeredJoinRunner(t, configPath)
	lock := &joinLockFake{}
	_, err := Join(JoinOptions{
		Addrs: []string{urlStr}, Pin: pin, PairingID: "p_writefail", Secret: "s_writefail",
		DeviceName: "writefail-dev", Offered: []string{"echo"}, DataDir: dir,
		Platform: "windows", PollInterval: time.Millisecond, PollDeadline: time.Second,
		Runner: runner, LockAcquire: lock.acquire,
		PublishWindowsTask: func(ServiceInstallOptions, *WindowsTaskOwnership) (*ServiceInstallResult, bool, error) {
			return &ServiceInstallResult{DefinitionPath: filepath.Join(dir, "task.xml"), Status: ServiceInstalled}, true, nil
		},
	})
	if err == nil || !strings.Contains(err.Error(), "join-pairing-consumed") {
		t.Fatalf("err = %v, want pairing-consumed write failure", err)
	}
	if got := countSchtasksVerb(runner, "/Run"); got != 0 {
		t.Fatalf("/Run calls = %d, want 0 after write failure", got)
	}
	if _, statErr := os.Stat(configPath); !os.IsNotExist(statErr) {
		t.Fatalf("config left behind after failed write: %v", statErr)
	}
	if lock.holding {
		t.Fatal("byte 0 still held after write failure")
	}
}

// /Run 失败：凭据已落盘，返回 result + 错误并给出手工命令；不重复启动。
func TestJoinWindowsRunFailureReportsManualCommand(t *testing.T) {
	hits := newHitCounter()
	urlStr, pin := newApprovedJoinServer(t, hits)
	dir := t.TempDir()
	configPath, _, _ := writeOldJoinMaterials(t, dir)
	runner := newVerbFailRunner(t, configPath, "/Run", 1, errors.New("schtasks: fake run failure"))
	lock := &joinLockFake{}
	res, err := Join(JoinOptions{
		Addrs: []string{urlStr}, Pin: pin, PairingID: "p_runfail", Secret: "s_runfail",
		DeviceName: "runfail-dev", Offered: []string{"echo"}, DataDir: dir,
		Platform: "windows", PollInterval: time.Millisecond, PollDeadline: time.Second,
		Runner: runner, LockAcquire: lock.acquire,
		PublishWindowsTask: func(ServiceInstallOptions, *WindowsTaskOwnership) (*ServiceInstallResult, bool, error) {
			return &ServiceInstallResult{DefinitionPath: filepath.Join(dir, "task.xml"), Status: ServiceInstalled}, true, nil
		},
	})
	if err == nil || !strings.Contains(err.Error(), "fake run failure") || !strings.Contains(err.Error(), "run manually: aru node run --config "+configPath) {
		t.Fatalf("err = %v, want run failure with manual command", err)
	}
	if strings.Contains(err.Error(), "join-pairing-consumed") {
		t.Fatalf("run failure wrongly reported as pairing-consumed: %v", err)
	}
	if res == nil || res.ConfigPath != configPath {
		t.Fatalf("result = %+v, want written config %s", res, configPath)
	}
	cfg, readErr := ReadNodeConfig(configPath)
	if readErr != nil || cfg.Device != "dev-svc" {
		t.Fatalf("config = %+v err=%v, want the new generation", cfg, readErr)
	}
	if got := countSchtasksVerb(&runner.windowsXMLRunner, "/Run"); got != 1 {
		t.Fatalf("/Run calls = %d, want exactly one attempt", got)
	}
}

// 两处封存在兑换前、collect 后与写前都被拒绝：兑换前零 HTTP；collect 之后
// 拒绝时旧材料不动、不发布；持字节 0 期间落下的封存在写前拒绝，旧 config
// 与旧 token 都不被删。
func TestJoinWindowsPublicationSeals(t *testing.T) {
	t.Run("before redeem old token seal makes zero HTTP", func(t *testing.T) {
		hits := newHitCounter()
		urlStr, pin := newApprovedJoinServer(t, hits)
		dir := t.TempDir()
		configPath := filepath.Join(dir, NodeConfigFilename)
		customToken := filepath.Join(dir, "custom.token")
		if err := WriteNodeConfig(dir, NodeConfigFile{
			Gateway: "https://old-gateway.test", GatewayPin: "sha256:" + strings.Repeat("b", 64),
			Device: "old-dev", TokenFile: customToken,
		}, "old-custom-token"); err != nil {
			t.Fatal(err)
		}
		oldCfg, err := os.ReadFile(configPath)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(customToken+NodeTokenLeavingSuffix, []byte("sealed"), 0o600); err != nil {
			t.Fatal(err)
		}
		runner := registeredJoinRunner(t, configPath)
		lock := &joinLockFake{}
		_, err = Join(JoinOptions{
			Addrs: []string{urlStr}, Pin: pin, PairingID: "p_seal1", Secret: "s_seal1",
			DeviceName: "seal1-dev", Offered: []string{"echo"}, DataDir: dir,
			Platform: "windows", PollInterval: time.Millisecond, PollDeadline: time.Second,
			Runner: runner, LockAcquire: lock.acquire,
			PublishWindowsTask: func(ServiceInstallOptions, *WindowsTaskOwnership) (*ServiceInstallResult, bool, error) {
				t.Error("publish ran despite a leftover seal")
				return nil, false, errors.New("unreachable")
			},
		})
		if err == nil || !strings.Contains(err.Error(), "leftover token seal "+customToken+NodeTokenLeavingSuffix) {
			t.Fatalf("err = %v, want old-token seal refusal", err)
		}
		assertNoJoinHTTP(t, hits)
		if got := len(runner.recorded()); got == 0 {
			t.Fatal("no task inspection before redeem")
		}
		raw, readErr := os.ReadFile(configPath)
		if readErr != nil || string(raw) != string(oldCfg) {
			t.Fatalf("old config changed: read=%v", readErr)
		}
	})

	t.Run("seal dropped during collect refuses before publication", func(t *testing.T) {
		hits := newHitCounter()
		urlStr, pin := newApprovedJoinServer(t, hits)
		dir := t.TempDir()
		configPath, tokenPath, oldCfg := writeOldJoinMaterials(t, dir)
		queries := 0
		runner := &timelineRunner{timeline: &publicationTimeline{}}
		runner.tasks = registeredJoinTasks(t, configPath)
		runner.onCall = func(verb string) {
			if verb != "/Query" {
				return
			}
			queries++
			// J1 两次查询，其后是 redeem/collect，J3 又从第三次查询开始。
			if queries == 3 {
				if err := os.WriteFile(tokenPath+NodeTokenLeavingSuffix, []byte("sealed"), 0o600); err != nil {
					t.Errorf("write seal: %v", err)
				}
			}
		}
		lock := &joinLockFake{}
		_, err := Join(JoinOptions{
			Addrs: []string{urlStr}, Pin: pin, PairingID: "p_seal2", Secret: "s_seal2",
			DeviceName: "seal2-dev", Offered: []string{"echo"}, DataDir: dir,
			Platform: "windows", PollInterval: time.Millisecond, PollDeadline: time.Second,
			Runner: runner, LockAcquire: lock.acquire,
			PublishWindowsTask: func(ServiceInstallOptions, *WindowsTaskOwnership) (*ServiceInstallResult, bool, error) {
				t.Error("publish ran despite a seal dropped during collect")
				return nil, false, errors.New("unreachable")
			},
		})
		if err == nil || !strings.Contains(err.Error(), "join-pairing-consumed") || !strings.Contains(err.Error(), "leftover token seal") {
			t.Fatalf("err = %v, want pairing-consumed seal refusal after collect", err)
		}
		if hits.count("/v1/pair/redeem") != 1 || hits.count("/v1/pair/collect") != 1 {
			t.Fatalf("http redeem=%d collect=%d, want 1/1", hits.count("/v1/pair/redeem"), hits.count("/v1/pair/collect"))
		}
		if got := countSchtasksVerb(&runner.windowsXMLRunner, "/Create"); got != 0 {
			t.Fatalf("/Create calls = %d, want 0", got)
		}
		if got := countSchtasksVerb(&runner.windowsXMLRunner, "/End"); got != 0 {
			t.Fatalf("/End calls = %d, want 0 (refusal precedes the stop)", got)
		}
		raw, readErr := os.ReadFile(configPath)
		if readErr != nil || string(raw) != string(oldCfg) {
			t.Fatalf("old config changed: read=%v", readErr)
		}
		if _, statErr := os.Stat(tokenPath); statErr != nil {
			t.Fatalf("old token lost: %v", statErr)
		}
		if _, statErr := os.Stat(tokenPath + NodeTokenLeavingSuffix); statErr != nil {
			t.Fatalf("seal removed: %v", statErr)
		}
	})

	t.Run("seal dropped while holding byte 0 refuses before write", func(t *testing.T) {
		hits := newHitCounter()
		urlStr, pin := newApprovedJoinServer(t, hits)
		dir := t.TempDir()
		configPath, tokenPath, oldCfg := writeOldJoinMaterials(t, dir)
		runner := registeredJoinRunner(t, configPath)
		lock := &joinLockFake{}
		lock.onAcquire = func(*joinLockFake) {
			if err := os.WriteFile(filepath.Join(dir, NodeTokenFilename)+NodeTokenLeavingSuffix, []byte("sealed"), 0o600); err != nil {
				t.Errorf("write seal: %v", err)
			}
		}
		_, err := Join(JoinOptions{
			Addrs: []string{urlStr}, Pin: pin, PairingID: "p_seal3", Secret: "s_seal3",
			DeviceName: "seal3-dev", Offered: []string{"echo"}, DataDir: dir,
			Platform: "windows", PollInterval: time.Millisecond, PollDeadline: time.Second,
			Runner: runner, LockAcquire: lock.acquire,
			PublishWindowsTask: func(ServiceInstallOptions, *WindowsTaskOwnership) (*ServiceInstallResult, bool, error) {
				t.Error("publish ran despite a seal dropped while holding byte 0")
				return nil, false, errors.New("unreachable")
			},
		})
		if err == nil || !strings.Contains(err.Error(), "join-pairing-consumed") || !strings.Contains(err.Error(), "leftover token seal") {
			t.Fatalf("err = %v, want pairing-consumed seal refusal under the lock", err)
		}
		if got := countSchtasksVerb(runner, "/Create"); got != 0 {
			t.Fatalf("/Create calls = %d, want 0", got)
		}
		raw, readErr := os.ReadFile(configPath)
		if readErr != nil || string(raw) != string(oldCfg) {
			t.Fatalf("old config damaged: read=%v", readErr)
		}
		if _, statErr := os.Stat(tokenPath); statErr != nil {
			t.Fatalf("old token removed before the seal check: %v", statErr)
		}
		if lock.holding {
			t.Fatal("byte 0 still held after seal refusal")
		}
	})
}
