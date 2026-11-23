package node

// R4 审查（commit 68d42ba）的五个 finding 反例：
//   R4-1 文件别名让凭据、任务和锁分属不同目录 → join 必须把解析后的 config
//        身份贯穿字节 1/字节 0/旧材料/发布/写配置。
//   R4-2 覆盖决定与二次停止用了两次不同的在册结果 → 真实发布只消费锁内快照。
//   R4-3 unchanged 漏掉任务禁用、缺 Triggers 直接失败。
//   R4-4 两个 XML 声明仍被当成在册。
//
// R4-1/R4-2 全部穿真实 Join 与真实 publishWindowsNodeTask（只注入命令出口、
// 锁与身份 resolver），不再整体替换发布函数：R4 指出注入发布看不见两次归属
// 查询之间的变化。规范身份用宿主绝对路径（真实临时目录），生成器与发布因此
// 在真实磁盘上跑；跨目录别名由注入的 resolver 映射（对应 Windows 句柄最终
// 路径，Linux 上不要求 Windows API）。

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// r4CanonicalLayout 在临时目录里铺一套 windows 形状的安装路径，并把 resolver
// 注入为「别名 → 规范」映射。返回规范 config 路径与一个已写入旧凭据的数据目录。
type r4Layout struct {
	canonDir    string
	canonConfig string
	aliasDir    string
}

func newR4Layout(t *testing.T) r4Layout {
	t.Helper()
	root := t.TempDir()
	layout := r4Layout{
		canonDir:    filepath.Join(root, "node"),
		canonConfig: filepath.Join(root, "node", NodeConfigFilename),
		aliasDir:    filepath.Join(root, "alias"),
	}
	previous := windowsInstallIdentityResolver
	t.Cleanup(func() { windowsInstallIdentityResolver = previous })
	previousUser := currentUser
	currentUser = func() (string, error) { return `ARUNET\alice`, nil }
	t.Cleanup(func() { currentUser = previousUser })
	// 别名输入（CLI data-dir 或 config 文件本身）一律解析到规范身份；规范
	// 身份自身幂等。其余路径（测试二进制 exe）映射到规范目录下的 aru。
	windowsInstallIdentityResolver = func(p string) (string, error) {
		switch {
		case p == layout.aliasDir || strings.HasPrefix(p, layout.aliasDir+string(filepath.Separator)):
			return layout.canonDir + strings.TrimPrefix(p, layout.aliasDir), nil
		case strings.HasPrefix(p, layout.canonDir):
			return p, nil
		default:
			return filepath.Join(layout.canonDir, "aru"), nil
		}
	}
	return layout
}

func (l r4Layout) writeOldMaterials(t *testing.T) {
	t.Helper()
	if err := WriteNodeConfig(l.canonDir, NodeConfigFile{
		Gateway: "https://old-gateway.test", GatewayPin: "sha256:" + strings.Repeat("b", 64),
		Device: "old-dev",
	}, "old-node-token"); err != nil {
		t.Fatal(err)
	}
}

// r4Lock 记录每次取锁用的目录，并把当前持锁状态暴露给断言。
type r4Lock struct {
	mu      sync.Mutex
	dirs    []string
	holding bool
	events  []string
}

func (l *r4Lock) acquire(dataDir string, _ time.Time) (func() error, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.dirs = append(l.dirs, dataDir)
	if l.holding {
		return nil, errNodeLockHeldForTest
	}
	l.holding = true
	l.events = append(l.events, "lock-acquire")
	return func() error {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.holding = false
		l.events = append(l.events, "lock-release")
		return nil
	}, nil
}

func (l *r4Lock) snapshot() ([]string, []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string{}, l.dirs...), append([]string{}, l.events...)
}

func countVerbs(runner *windowsXMLRunner, verb string) int {
	n := 0
	for _, c := range runner.recorded() {
		if len(c) >= 2 && c[0] == "schtasks" && c[1] == verb {
			n++
		}
	}
	return n
}

func queryTargets(runner *windowsXMLRunner) []string {
	var targets []string
	for _, c := range runner.recorded() {
		if len(c) >= 4 && c[1] == "/Query" {
			targets = append(targets, c[3])
		}
	}
	return targets
}

func createCalls(runner *windowsXMLRunner) [][]string {
	var calls [][]string
	for _, c := range runner.recorded() {
		if len(c) >= 2 && c[1] == "/Create" {
			calls = append(calls, c)
		}
	}
	return calls
}

// R4-1：data-dir 是别名时，字节 1、字节 0、旧材料、发布入参、锁内快照与
// /Run 必须全部指向解析后的规范目录与规范任务名；别名目录不得出现任何任务
// 或新凭据。改坏「解析结果被丢弃」（用原拼写取锁/发布）本测试变红。
func TestR4JoinAliasUsesResolvedIdentityEverywhere(t *testing.T) {
	layout := newR4Layout(t)
	layout.writeOldMaterials(t)
	canonicalTask, err := WindowsNodeTaskName(layout.canonConfig)
	if err != nil {
		t.Fatal(err)
	}
	aliasTask, err := WindowsNodeTaskName(filepath.Join(layout.aliasDir, NodeConfigFilename))
	if err != nil {
		t.Fatal(err)
	}
	if aliasTask == canonicalTask {
		t.Fatal("fixture must derive different task names for alias and canonical configs")
	}
	hits := newHitCounter()
	urlStr, pin := newApprovedJoinServer(t, hits)
	runner := &windowsXMLRunner{tasks: map[string][]byte{canonicalTask: windowsJoinOwnedTask(layout.canonConfig)}}
	lock := &r4Lock{}
	var gotPubOpts ServiceInstallOptions
	var gotPubLocked *WindowsTaskOwnership
	publishCalls := 0
	// Windows 生成器只接受盘符/UNC，本例规范路径是宿主临时目录，故注入
	// PublishWindowsTask 断言传给发布的 ConfigPath/DataDir 与锁内快照全规范；
	// 完整 Join+真实 publishWindowsNodeTask 由 TestR4JoinPublisherConsumesLockedSnapshot 锁定。
	res, err := Join(JoinOptions{
		Addrs: []string{urlStr}, Pin: pin, PairingID: "p_r4alias", Secret: "s_r4alias",
		DeviceName: "alias-dev", Offered: []string{"echo"}, DataDir: layout.aliasDir,
		Platform: "windows", PollInterval: time.Millisecond, PollDeadline: time.Second,
		Runner: runner, LockAcquire: lock.acquire, SystemDir: `C:\Windows\System32`,
		PublishWindowsTask: func(so ServiceInstallOptions, locked *WindowsTaskOwnership) (*ServiceInstallResult, bool, error) {
			publishCalls++
			gotPubOpts = so
			gotPubLocked = locked
			return &ServiceInstallResult{
				DefinitionPath: filepath.Join(so.DataDir, canonicalTask+".task.xml"),
				Status:         ServiceReplaced,
			}, true, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res == nil || res.ConfigPath != layout.canonConfig {
		t.Fatalf("result = %+v, want canonical config %s", res, layout.canonConfig)
	}
	if publishCalls != 1 {
		t.Fatalf("PublishWindowsTask calls = %d, want 1", publishCalls)
	}
	if gotPubOpts.ConfigPath != layout.canonConfig || gotPubOpts.DataDir != layout.canonDir {
		t.Fatalf("publish opts = %+v, want ConfigPath=%q DataDir=%q", gotPubOpts, layout.canonConfig, layout.canonDir)
	}
	if gotPubLocked == nil || !gotPubLocked.Exists || gotPubLocked.TaskName != canonicalTask {
		t.Fatalf("publish locked snapshot = %+v, want Exists=true TaskName=%s", gotPubLocked, canonicalTask)
	}
	dirs, _ := lock.snapshot()
	if len(dirs) == 0 {
		t.Fatal("no lock acquisition recorded")
	}
	for _, dir := range dirs {
		if dir != layout.canonDir {
			t.Fatalf("lock acquired on %q, want canonical %q (all: %v)", dir, layout.canonDir, dirs)
		}
	}
	for _, target := range queryTargets(runner) {
		if target == aliasTask {
			t.Fatalf("task query used alias-derived name %q: %v", aliasTask, runner.recorded())
		}
	}
	if got := countVerbs(runner, "/End"); got != 2 {
		t.Fatalf("/End calls = %d, want first stop + second stop on the canonical task", got)
	}
	runCalls := 0
	for _, c := range runner.recorded() {
		if len(c) >= 2 && c[1] == "/Run" {
			runCalls++
			if !strings.Contains(strings.Join(c, " "), canonicalTask) {
				t.Fatalf("/Run = %v, want canonical task %s", c, canonicalTask)
			}
		}
	}
	if runCalls != 1 {
		t.Fatalf("/Run calls = %d, want 1", runCalls)
	}
	// 真实旧材料只在规范目录处理：旧 token 被删、新 token 与 config 落在规范目录。
	raw, readErr := os.ReadFile(filepath.Join(layout.canonDir, NodeTokenFilename))
	if readErr != nil || strings.TrimSpace(string(raw)) != "tok-svc" {
		t.Fatalf("canonical token = %q err=%v, want the new generation", raw, readErr)
	}
	cfg, readErr := ReadNodeConfig(layout.canonConfig)
	if readErr != nil || cfg.Device != "dev-svc" {
		t.Fatalf("canonical config = %+v err=%v, want the new generation", cfg, readErr)
	}
	// 别名目录不得被当成安装目录（不得创建任务副本、锁或凭据）。
	if _, statErr := os.Stat(layout.aliasDir); !os.IsNotExist(statErr) {
		t.Fatalf("alias data dir was materialized: %v", statErr)
	}
	if hits.count("/v1/pair/redeem") != 1 || hits.count("/v1/pair/collect") != 1 {
		t.Fatalf("http redeem=%d collect=%d, want 1/1", hits.count("/v1/pair/redeem"), hits.count("/v1/pair/collect"))
	}
}

// r4FlipRunner 在第 flipAt 次 /Query 之后把同归属任务登记进系统侧：用来模拟
// 「锁内重查看到缺席，之后调度器出现同名同归属任务」。任何后续查询都会看到
// 它在册——如果真实发布又查了一次归属，就会据此 /F 覆盖。
type r4FlipRunner struct {
	windowsXMLRunner
	flipAt  int
	queries int
	name    string
	def     []byte
	flipped bool
}

func (r *r4FlipRunner) Run(name string, args ...string) ([]byte, error) {
	if name == "schtasks" && len(args) >= 2 && args[0] == "/Query" {
		r.queries++
		// 先翻状态再应答：第 flipAt 次（一次多余归属查询）直接看到任务在册。
		if r.queries >= r.flipAt && !r.flipped {
			if r.tasks == nil {
				r.tasks = map[string][]byte{}
			}
			r.tasks[r.name] = r.def
			r.flipped = true
		}
	}
	return r.windowsXMLRunner.Run(name, args...)
}

// R4-2：完整 Join + 真实 publishWindowsNodeTask 默认闭包。resolver 把宿主路径
// 映射成 Windows 形状身份、exe 映射成 C:\Program Files\aru\aru.exe；因 canonical
// 非宿主绝对路径，Join 磁盘仍落在宿主临时目录，而任务动作与派生任务名用 Windows
// 形状。锁内快照说缺席时，真实发布不得再查询归属、不得 /F 覆盖、也不得跳过
// 二次停止的判定依据（快照是唯一来源）；快照说在册时必须 /F 且二次 /End 两次。
func TestR4JoinPublisherConsumesLockedSnapshot(t *testing.T) {
	const (
		winExe    = `C:\Program Files\aru\aru.exe`
		winConfig = `C:\Users\alice\AppData\Local\aru\node\node.json`
	)
	for _, tc := range []struct {
		name            string
		registered      bool
		wantCreateForce bool
		wantEnd         int
	}{
		{name: "locked snapshot absent", registered: false, wantCreateForce: false, wantEnd: 0},
		{name: "locked snapshot present", registered: true, wantCreateForce: true, wantEnd: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hostDir := t.TempDir()
			hostConfig := filepath.Join(hostDir, NodeConfigFilename)
			if err := WriteNodeConfig(hostDir, NodeConfigFile{
				Gateway: "https://old-gateway.test", GatewayPin: "sha256:" + strings.Repeat("b", 64),
				Device: "old-dev",
			}, "old-node-token"); err != nil {
				t.Fatal(err)
			}
			prevResolver := windowsInstallIdentityResolver
			windowsInstallIdentityResolver = func(p string) (string, error) {
				switch p {
				case hostConfig, winConfig:
					return winConfig, nil
				default:
					return winExe, nil
				}
			}
			t.Cleanup(func() { windowsInstallIdentityResolver = prevResolver })
			prevUser := currentUser
			currentUser = func() (string, error) { return `ARUNET\alice`, nil }
			t.Cleanup(func() { currentUser = prevUser })

			canonicalTask, err := WindowsNodeTaskName(winConfig)
			if err != nil {
				t.Fatal(err)
			}
			hits := newHitCounter()
			urlStr, pin := newApprovedJoinServer(t, hits)
			runner := &r4FlipRunner{
				windowsXMLRunner: windowsXMLRunner{},
				// 第 7 次查询是 StopAndLock 的锁内重查（派生名）；缺席场景在它
				// 之后登记任务，模拟「快照之后系统才出现同归属任务」——任何
				// 多余的归属查询都会看到它在册并据此 /F。
				flipAt: 8,
				name:   canonicalTask,
				def:    windowsJoinOwnedTask(winConfig),
			}
			if tc.registered {
				runner.tasks = map[string][]byte{canonicalTask: windowsJoinOwnedTask(winConfig)}
			}
			lock := &r4Lock{}
			// 完整 Join + 真实 publishWindowsNodeTask：PublishWindowsTask 保持 nil。
			res, err := Join(JoinOptions{
				Addrs: []string{urlStr}, Pin: pin, PairingID: "p_r4snap", Secret: "s_r4snap",
				DeviceName: "snap-dev", Offered: []string{"echo"}, DataDir: hostDir,
				Platform: "windows", PollInterval: time.Millisecond, PollDeadline: time.Second,
				Runner: runner, LockAcquire: lock.acquire, SystemDir: `C:\Windows\System32`,
			})
			if err != nil {
				t.Fatal(err)
			}
			if res == nil || res.ConfigPath != hostConfig {
				t.Fatalf("result = %+v, want host config %s", res, hostConfig)
			}
			cfg, readErr := ReadNodeConfig(hostConfig)
			if readErr != nil || cfg.Device != "dev-svc" {
				t.Fatalf("host config = %+v err=%v, want new generation written on host disk", cfg, readErr)
			}
			// 生产发布不得二次查询归属：查询次数固定为 7（J1 2 + J3 2 +
			// StopAndLock 的 Inspect 2 + 锁内重查 1）。
			if got := countVerbs(&runner.windowsXMLRunner, "/Query"); got != 7 {
				t.Fatalf("/Query calls = %d, want 7 (publication must not re-query ownership): %v",
					got, runner.recorded())
			}
			creates := createCalls(&runner.windowsXMLRunner)
			if len(creates) != 1 {
				t.Fatalf("/Create calls = %d, want 1: %v", len(creates), runner.recorded())
			}
			if len(runner.xmlPayloads) != 1 {
				t.Fatalf("xml payloads = %d, want 1", len(runner.xmlPayloads))
			}
			action, parseErr := parseWindowsTaskAction(runner.xmlPayloads[0])
			if parseErr != nil {
				t.Fatalf("parse published task XML: %v", parseErr)
			}
			if action.ArUPath != winExe || action.ConfigPath != winConfig {
				t.Fatalf("published task action = %+v, want Windows paths ArUPath=%q ConfigPath=%q",
					action, winExe, winConfig)
			}
			forced := false
			for _, arg := range creates[0] {
				if arg == "/F" {
					forced = true
				}
			}
			if forced != tc.wantCreateForce {
				t.Fatalf("/Create = %v, want forced=%v from the locked snapshot", creates[0], tc.wantCreateForce)
			}
			if got := countVerbs(&runner.windowsXMLRunner, "/End"); got != tc.wantEnd {
				t.Fatalf("/End calls = %d, want %d from the same locked snapshot: %v",
					got, tc.wantEnd, runner.recorded())
			}
			if got := countVerbs(&runner.windowsXMLRunner, "/Run"); got != 1 {
				t.Fatalf("/Run calls = %d, want 1", got)
			}
			if tc.registered {
				// 在册快照下发布后必须真的把任务登记成新定义，且 /F 只出现一次。
				if def, ok := runner.tasks[canonicalTask]; !ok || len(def) == 0 {
					t.Fatalf("task not registered after forced publication: %v", runner.recorded())
				}
			}
		})
	}
}

// 快照与 config 派生身份不一致、或在册快照缺定义字节时，真实发布必须 fail
// loud，而不是退回自己的第二次查询。
func TestR4PublishRejectsInconsistentLockedSnapshot(t *testing.T) {
	spec, dir := hostSpec(t, `C:\Program Files\aru\aru.exe`, `C:\Users\alice\AppData\Local\aru\node\node.json`)
	spec.SystemDir = `C:\Windows\System32`
	foreign, err := WindowsNodeTaskName(`C:\other\node.json`)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		locked *WindowsTaskOwnership
		want   string
	}{
		{
			name:   "foreign task name",
			locked: &WindowsTaskOwnership{TaskName: foreign, Exists: false},
			want:   "scheduled task snapshot mismatch",
		},
		{
			name:   "installed without definition",
			locked: &WindowsTaskOwnership{Exists: true},
			want:   "reports an installed task without a definition",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &windowsXMLRunner{}
			opts := ServiceInstallOptions{
				ArUPath: spec.ArUPath, ConfigPath: spec.ConfigPath, DataDir: dir,
				User: spec.User, SystemDir: spec.SystemDir, Runner: runner, Goos: "windows",
			}
			_, _, err := publishWindowsNodeTask(opts, false, tc.locked)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %s", err, tc.want)
			}
			if got := len(runner.recorded()); got != 0 {
				t.Fatalf("inconsistent snapshot still issued %d commands: %v", got, runner.recorded())
			}
		})
	}
}

// R4-3：unchanged 必须在系统侧任务被禁用或缺 Triggers 时收敛为 /Create /F，
// 不得报 unchanged，也不得把「缺 Triggers」当成解析错误。
func TestR4WindowsUnchangedConvergesOnEnabledAndTriggerDrift(t *testing.T) {
	mutations := []struct {
		name   string
		mutate func(string) string
	}{
		{
			name: "global enabled flipped off",
			mutate: func(xml string) string {
				return strings.Replace(xml,
					"<Enabled>true</Enabled>\n    <Hidden>false</Hidden>",
					"<Enabled>false</Enabled>\n    <Hidden>false</Hidden>", 1)
			},
		},
		{
			name: "triggers removed",
			mutate: func(xml string) string {
				start := strings.Index(xml, "<Triggers>")
				end := strings.Index(xml, "</Triggers>")
				if start < 0 || end < 0 {
					return xml
				}
				return xml[:start] + xml[end+len("</Triggers>"):]
			},
		},
		{
			name: "repetition interval drifted",
			mutate: func(xml string) string {
				return strings.Replace(xml, "<Interval>PT1M</Interval>", "<Interval>PT5M</Interval>", 1)
			},
		},
	}
	for _, tc := range mutations {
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
			if err := os.WriteFile(filepath.Join(dir, taskName+".task.xml"), def, 0o600); err != nil {
				t.Fatal(err)
			}
			text, err := decodeWindowsTaskXMLText(def)
			if err != nil {
				t.Fatal(err)
			}
			mutated := tc.mutate(string(text))
			if mutated == string(text) {
				t.Fatal("mutation did not change the definition")
			}
			runner := &windowsXMLRunner{tasks: map[string][]byte{taskName: encodeWindowsTaskText(mutated)}}
			res, err := InstallNodeService(ServiceInstallOptions{
				ArUPath: spec.ArUPath, ConfigPath: spec.ConfigPath, DataDir: dir,
				Goos: "windows", User: spec.User, Runner: runner,
			})
			if err != nil {
				t.Fatalf("install failed instead of converging: %v", err)
			}
			if res.Status != ServiceReplaced {
				t.Fatalf("status = %q, want %q after drift", res.Status, ServiceReplaced)
			}
			creates := createCalls(runner)
			if len(creates) != 1 || !strings.Contains(strings.Join(creates[0], " "), "/F") {
				t.Fatalf("/Create = %v, want one forced create", creates)
			}
		})
	}
}

// R4-4：根前出现两个 XML 声明必须按坏 XML 拒绝（task-query-failed），不得当成
// 在册定义进入归属逻辑。
func TestR4WindowsTaskXMLRejectsSecondDeclaration(t *testing.T) {
	spec, _ := hostSpec(t, `C:\Program Files\aru\aru.exe`, `C:\Users\alice\AppData\Local\aru\node\node.json`)
	def, err := WindowsTaskXML(spec)
	if err != nil {
		t.Fatal(err)
	}
	taskName, err := WindowsNodeTaskName(spec.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	text, err := decodeWindowsTaskXMLText(def)
	if err != nil {
		t.Fatal(err)
	}
	doubled := `<?xml version="1.0" encoding="UTF-16"?>` + "\n" + string(text)
	runner := &windowsXMLRunner{}
	runner.tasks = map[string][]byte{taskName: encodeWindowsTaskText(doubled)}
	if _, err := queryWindowsTaskDefinition(runner, taskName); err == nil ||
		!strings.Contains(err.Error(), "task-query-failed") {
		t.Fatalf("err = %v, want task-query-failed for a second XML declaration", err)
	}
	// 单声明对照仍然在册。
	runner.tasks = map[string][]byte{taskName: def}
	if _, err := queryWindowsTaskDefinition(runner, taskName); err != nil {
		t.Fatalf("single declaration rejected: %v", err)
	}
}
