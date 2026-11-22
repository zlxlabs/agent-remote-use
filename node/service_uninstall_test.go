package node

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

type uninstallCommand struct {
	name string
	args []string
}

type uninstallRunner struct {
	calls []uninstallCommand
	fail  int
	// events 与锁 fake 共享的调用时间线（nil = 不记录）：把 schtasks 调用
	// 与 acquire/release 交错排成单列，持锁窗口断言用。
	events *[]string
	// tasks 模拟系统侧任务在册表：任务名 → 定义 XML；nil/缺省 = 真实 absent HRESULT。
	tasks map[string][]byte
	// holding 指向锁 fake 的当前持有状态；/Delete 时记下 deleteHeld。
	holding    *bool
	deleteHeld *bool
	// failQuery 为 1-based 查询序号；命中后该次 /Query 返回故障。
	failQuery  int
	queryCount int
}

func (r *uninstallRunner) Run(name string, args ...string) ([]byte, error) {
	r.calls = append(r.calls, uninstallCommand{name: name, args: append([]string(nil), args...)})
	if r.events != nil {
		*r.events = append(*r.events, args[0])
	}
	if name == "schtasks" && len(args) >= 1 && args[0] == "/Delete" && r.holding != nil && r.deleteHeld != nil {
		held := *r.holding
		*r.deleteHeld = held
	}
	if name == "schtasks" && len(args) >= 3 && args[0] == "/Query" && args[1] == "/TN" {
		r.queryCount++
		if r.failQuery != 0 && r.queryCount == r.failQuery {
			return nil, errors.New("schtasks: access is denied to the remote Task Scheduler service")
		}
		if def, ok := r.tasks[args[2]]; ok && def != nil {
			return def, nil
		}
		return nil, taskQueryExitError(args[2], 0x80070002, fmt.Sprintf("ERROR: task %s does not exist", args[2]))
	}
	if r.fail == len(r.calls) {
		return nil, errors.New("command failed")
	}
	return nil, nil
}

// unlockWaitLock 是测试注入的锁原语：记录调用与截止时间，立即成功并返回
// 立即解锁的 release；held 为真时模拟锁被占（超时 fail loud 路径）。
// events 与 runner 共享时间线：acquire 成功记 lock-acquire，release 记
// lock-release——schtasks /Delete 必须落在两者之间（持锁删除）。
// holding 在成功 acquire 到 release 返回前为 true，供 I6 副作用断言。
type unlockWaitLock struct {
	calls         int
	deadline      time.Time
	held          bool
	holding       bool
	events        *[]string
	releaseErr    error
	beforeRelease func()
}

func (w *unlockWaitLock) acquire(dataDir string, deadline time.Time) (func() error, error) {
	w.calls++
	w.deadline = deadline
	if w.held {
		return nil, fmt.Errorf("acquire %s: %w", filepath.Join(dataDir, "node.lock"), errNodeLockHeldForTest)
	}
	w.holding = true
	if w.events != nil {
		*w.events = append(*w.events, "lock-acquire")
	}
	return func() error {
		if w.beforeRelease != nil {
			w.beforeRelease()
		}
		w.holding = false
		if w.events != nil {
			*w.events = append(*w.events, "lock-release")
		}
		return w.releaseErr
	}, nil
}

// errNodeLockHeldForTest 模拟 cmd/aru 锁实现的占用哨兵（node 包不 import
// cmd 层；错误文本经由 StopDeadline 超时链路断言）。
var errNodeLockHeldForTest = errors.New("node.lock held by another node process")

func TestUninstallNodeServiceRunsPlatformCommandsAndRemovesDefinition(t *testing.T) {
	// darwin 与 linux 保持原断言（windows 分支语义变化见下方专属测试）。
	t.Run("darwin", func(t *testing.T) {
		home, dataDir := t.TempDir(), t.TempDir()
		definition := filepath.Join(home, "Library", "LaunchAgents", nodeServiceLabel+".plist")
		if err := os.MkdirAll(filepath.Dir(definition), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(definition, []byte("definition"), 0o600); err != nil {
			t.Fatal(err)
		}
		runner := &uninstallRunner{}
		if err := UninstallNodeService(ServiceUninstallOptions{Goos: "darwin", HomeDir: home, DataDir: dataDir, UID: 501, Runner: runner}); err != nil {
			t.Fatal(err)
		}
		want := []uninstallCommand{{name: "launchctl", args: []string{"bootout", "gui/501", definition}}}
		if !reflect.DeepEqual(runner.calls, want) {
			t.Fatalf("argv=%+v want=%+v", runner.calls, want)
		}
		if _, err := os.Stat(definition); !os.IsNotExist(err) {
			t.Fatalf("service definition still exists: %v", err)
		}
	})
	t.Run("linux", func(t *testing.T) {
		home := t.TempDir()
		definition := filepath.Join(home, ".config", "systemd", "user", nodeServiceName+".service")
		if err := os.MkdirAll(filepath.Dir(definition), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(definition, []byte("definition"), 0o600); err != nil {
			t.Fatal(err)
		}
		runner := &uninstallRunner{}
		if err := UninstallNodeService(ServiceUninstallOptions{Goos: "linux", HomeDir: home, Runner: runner}); err != nil {
			t.Fatal(err)
		}
		want := []uninstallCommand{
			{name: "systemctl", args: []string{"--user", "disable", "--now", nodeServiceName + ".service"}},
			{name: "systemctl", args: []string{"--user", "daemon-reload"}},
		}
		if !reflect.DeepEqual(runner.calls, want) {
			t.Fatalf("argv=%+v want=%+v", runner.calls, want)
		}
		if _, err := os.Stat(definition); !os.IsNotExist(err) {
			t.Fatalf("service unit still exists: %v", err)
		}
	})
}

// windows 卸载先核验系统任务归属，再 /End、限时持锁、/Delete 与删派生名
// 副本。锁是唯一阳性退出证明。副本缺失也不跳过系统任务归属查询；改坏顺序
// （没拿锁就 /Delete）或超时路径时本测试变红。
func TestUninstallWindowsStopsThenDeletesUnderLock(t *testing.T) {
	configPath := `C:\Users\alice\AppData\Local\aru\node\node.json`
	dataDir := t.TempDir()
	xmlPath := filepath.Join(dataDir, goldenWindowsTaskName+".task.xml")
	if err := os.WriteFile(xmlPath, []byte("definition"), 0o600); err != nil {
		t.Fatal(err)
	}
	ownedDef, err := WindowsTaskXML(ServiceSpec{ArUPath: `C:\Program Files\aru\aru.exe`, ConfigPath: configPath, DataDir: dataDir, User: `ARUNET\alice`})
	if err != nil {
		t.Fatal(err)
	}
	runner := &uninstallRunner{tasks: map[string][]byte{goldenWindowsTaskName: ownedDef}}
	var timeline []string
	runner.events = &timeline
	lock := &unlockWaitLock{events: &timeline}
	if err := UninstallNodeService(ServiceUninstallOptions{
		Goos: "windows", DataDir: dataDir, Runner: runner,
		ConfigPath: configPath, LockAcquire: lock.acquire, StopDeadline: 20 * time.Millisecond,
	}); err != nil {
		t.Fatal(err)
	}
	want := []uninstallCommand{
		{name: "schtasks", args: []string{"/Query", "/TN", "aru-node", "/XML", "/HRESULT"}},
		{name: "schtasks", args: []string{"/Query", "/TN", goldenWindowsTaskName, "/XML", "/HRESULT"}},
		{name: "schtasks", args: []string{"/End", "/TN", goldenWindowsTaskName}},
		{name: "schtasks", args: []string{"/Query", "/TN", goldenWindowsTaskName, "/XML", "/HRESULT"}},
		{name: "schtasks", args: []string{"/Delete", "/F", "/TN", goldenWindowsTaskName}},
	}
	if !reflect.DeepEqual(runner.calls, want) {
		t.Fatalf("argv=%+v want=%+v", runner.calls, want)
	}
	if lock.calls != 1 || lock.deadline.IsZero() {
		t.Fatalf("lock acquire calls=%d deadline=%v, want exactly one bounded acquire", lock.calls, lock.deadline)
	}
	// 持锁窗口：锁内重查与 /Delete 必须落在 acquire 与 release 之间——假
	// release 为空函数或按副本跳过 /Delete 时这条顺序无法证明。
	wantTimeline := []string{"/Query", "/Query", "/End", "lock-acquire", "/Query", "/Delete", "lock-release"}
	if !reflect.DeepEqual(timeline, wantTimeline) {
		t.Fatalf("timeline=%+v want=%+v", timeline, wantTimeline)
	}
	if _, err := os.Stat(xmlPath); !os.IsNotExist(err) {
		t.Fatalf("task copy still exists: %v", err)
	}
}

// 副本缺失（任务从未装过）：无 /End 无 /Delete，锁等待仍必须发生——退出
// 证明不依赖任务在册性。改坏为「无任务直接跳过锁」时本测试变红。
func TestUninstallWindowsWithoutTaskCopyStillWaitsLock(t *testing.T) {
	configPath := `C:\Users\alice\AppData\Local\aru\node\node.json`
	runner := &uninstallRunner{}
	lock := &unlockWaitLock{}
	if err := UninstallNodeService(ServiceUninstallOptions{
		Goos: "windows", DataDir: t.TempDir(), Runner: runner,
		ConfigPath: configPath, LockAcquire: lock.acquire,
	}); err != nil {
		t.Fatal(err)
	}
	for _, c := range runner.calls {
		if c.args[0] == "/End" || c.args[0] == "/Delete" {
			t.Fatalf("unexpected task command without registered copy: %+v", c)
		}
	}
	if lock.calls != 1 {
		t.Fatalf("lock acquire calls=%d, want 1", lock.calls)
	}
}

// 锁限时拿不到 → node-still-running fail loud，任务与任务副本材料保留；
// 同目录手工节点占用锁正是这个路径。改坏为超时后继续删除时本测试变红。
func TestUninstallWindowsLockTimeoutFailsLoudKeepingMaterials(t *testing.T) {
	configPath := `C:\Users\alice\AppData\Local\aru\node\node.json`
	dataDir := t.TempDir()
	xmlPath := filepath.Join(dataDir, goldenWindowsTaskName+".task.xml")
	if err := os.WriteFile(xmlPath, []byte("definition"), 0o600); err != nil {
		t.Fatal(err)
	}
	ownedDef, err := WindowsTaskXML(ServiceSpec{ArUPath: `C:\Program Files\aru\aru.exe`, ConfigPath: configPath, DataDir: dataDir, User: `ARUNET\alice`})
	if err != nil {
		t.Fatal(err)
	}
	runner := &uninstallRunner{tasks: map[string][]byte{goldenWindowsTaskName: ownedDef}}
	lock := &unlockWaitLock{held: true}
	err = UninstallNodeService(ServiceUninstallOptions{
		Goos: "windows", DataDir: dataDir, Runner: runner,
		ConfigPath: configPath, LockAcquire: lock.acquire, StopDeadline: 10 * time.Millisecond,
	})
	if err == nil || !strings.Contains(err.Error(), "node-still-running") {
		t.Fatalf("err = %v, want node-still-running", err)
	}
	if _, statErr := os.Stat(xmlPath); statErr != nil {
		t.Fatalf("task copy removed after timeout: %v", statErr)
	}
	for _, c := range runner.calls {
		if c.args[0] == "/Delete" {
			t.Fatalf("delete issued despite lock timeout: %+v", c)
		}
	}
}

// 无退出码的查询故障在停阶段 fail loud：不能冒充「任务不在册」跳过 /End。
func TestUninstallWindowsQueryFailureFailsLoud(t *testing.T) {
	configPath := `C:\Users\alice\AppData\Local\aru\node\node.json`
	runner := &queryFailureRunner{}
	lock := &unlockWaitLock{}
	err := UninstallNodeService(ServiceUninstallOptions{
		Goos: "windows", DataDir: t.TempDir(), Runner: runner,
		ConfigPath: configPath, LockAcquire: lock.acquire,
	})
	if err == nil || strings.Contains(err.Error(), "node-still-running") {
		t.Fatalf("err = %v, want query failure before lock", err)
	}
	if lock.calls != 0 {
		t.Fatalf("lock acquire calls=%d, want none before stop", lock.calls)
	}
}

// queryFailureRunner 让所有 schtasks 查询返回没有可提取退出码的故障。
type queryFailureRunner struct{ calls int }

func (r *queryFailureRunner) Run(name string, args ...string) ([]byte, error) {
	r.calls++
	if name == "schtasks" && args[0] == "/Query" {
		return nil, errors.New("schtasks: access is denied to the remote Task Scheduler service")
	}
	return nil, nil
}

func ownedWindowsTaskDefinition(t *testing.T, configPath, dataDir string) []byte {
	t.Helper()
	def, err := WindowsTaskXML(ServiceSpec{ArUPath: `C:\Program Files\aru\aru.exe`, ConfigPath: configPath, DataDir: dataDir, User: `ARUNET\alice`})
	if err != nil {
		t.Fatal(err)
	}
	return def
}

func uninstallSawDelete(calls []uninstallCommand) bool {
	for _, c := range calls {
		if len(c.args) > 0 && c.args[0] == "/Delete" {
			return true
		}
	}
	return false
}

// I5：系统在册/缺席 × 副本有/无 四组合。/Delete 只跟锁内重查的系统在册状态，
// 不跟本地 XML。改坏为副本决定删除时「在册无副本」不再发 /Delete，「缺席有
// 副本」会误发 /Delete，本表变红。
func TestUninstallWindowsDeleteFollowsSystemRegistration(t *testing.T) {
	configPath := `C:\Users\alice\AppData\Local\aru\node\node.json`
	cases := []struct {
		name       string
		registered bool
		copy       bool
		wantDelete bool
		wantEnd    bool
	}{
		{name: "registered with copy", registered: true, copy: true, wantDelete: true, wantEnd: true},
		{name: "registered without copy", registered: true, copy: false, wantDelete: true, wantEnd: true},
		{name: "absent with copy", registered: false, copy: true, wantDelete: false, wantEnd: false},
		{name: "absent without copy", registered: false, copy: false, wantDelete: false, wantEnd: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			xmlPath := filepath.Join(dataDir, goldenWindowsTaskName+".task.xml")
			if tc.copy {
				if err := os.WriteFile(xmlPath, []byte("definition"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			tasks := map[string][]byte{}
			if tc.registered {
				tasks[goldenWindowsTaskName] = ownedWindowsTaskDefinition(t, configPath, dataDir)
			}
			var deleteHeld bool
			lock := &unlockWaitLock{}
			runner := &uninstallRunner{tasks: tasks, holding: &lock.holding, deleteHeld: &deleteHeld}
			if err := UninstallNodeService(ServiceUninstallOptions{
				Goos: "windows", DataDir: dataDir, Runner: runner,
				ConfigPath: configPath, LockAcquire: lock.acquire, StopDeadline: 20 * time.Millisecond,
			}); err != nil {
				t.Fatal(err)
			}
			gotDelete, gotEnd := uninstallSawDelete(runner.calls), false
			for _, c := range runner.calls {
				if len(c.args) > 0 && c.args[0] == "/End" {
					gotEnd = true
				}
			}
			if gotDelete != tc.wantDelete {
				t.Fatalf("delete issued=%v want %v calls=%+v", gotDelete, tc.wantDelete, runner.calls)
			}
			if gotEnd != tc.wantEnd {
				t.Fatalf("end issued=%v want %v calls=%+v", gotEnd, tc.wantEnd, runner.calls)
			}
			if tc.wantDelete && !deleteHeld {
				t.Fatal("/Delete issued while lock not held")
			}
			if _, err := os.Stat(xmlPath); !os.IsNotExist(err) {
				t.Fatalf("task copy remains: %v", err)
			}
			if lock.calls != 1 {
				t.Fatalf("lock acquire calls=%d, want 1", lock.calls)
			}
			if lock.holding {
				t.Fatal("lock still held after uninstall returned")
			}
		})
	}
}

// release 是可能失败的真实系统调用。改坏为 defer _=release() 时本测试变红。
func TestUninstallWindowsReleaseErrorIsReturned(t *testing.T) {
	configPath := `C:\Users\alice\AppData\Local\aru\node\node.json`
	dataDir := t.TempDir()
	xmlPath := filepath.Join(dataDir, goldenWindowsTaskName+".task.xml")
	if err := os.WriteFile(xmlPath, []byte("definition"), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := &uninstallRunner{tasks: map[string][]byte{
		goldenWindowsTaskName: ownedWindowsTaskDefinition(t, configPath, dataDir),
	}}
	lock := &unlockWaitLock{releaseErr: errors.New("unlock: handle already closed")}
	err := UninstallNodeService(ServiceUninstallOptions{
		Goos: "windows", DataDir: dataDir, Runner: runner,
		ConfigPath: configPath, LockAcquire: lock.acquire,
	})
	if err == nil || !strings.Contains(err.Error(), "unlock: handle already closed") {
		t.Fatalf("err=%v, want visible release failure", err)
	}
	if !uninstallSawDelete(runner.calls) {
		t.Fatalf("release error skipped /Delete: %+v", runner.calls)
	}
	if _, statErr := os.Stat(xmlPath); !os.IsNotExist(statErr) {
		t.Fatalf("copy remains after cleanup-then-release-error: %v", statErr)
	}
}

// I6：/Delete、副本删除、Cleanup 均在 holding=true 窗口内；release 之后 holding
// 为 false。改坏为锁外清理或提前 release 时本测试变红。
func TestUninstallWindowsHeldWindowCoversDeleteCopyAndCleanup(t *testing.T) {
	configPath := `C:\Users\alice\AppData\Local\aru\node\node.json`
	dataDir := t.TempDir()
	xmlPath := filepath.Join(dataDir, goldenWindowsTaskName+".task.xml")
	if err := os.WriteFile(xmlPath, []byte("definition"), 0o600); err != nil {
		t.Fatal(err)
	}
	var timeline []string
	lock := &unlockWaitLock{events: &timeline}
	var deleteHeld, cleanupHeld, copyGoneAtRelease bool
	runner := &uninstallRunner{
		tasks:  map[string][]byte{goldenWindowsTaskName: ownedWindowsTaskDefinition(t, configPath, dataDir)},
		events: &timeline, holding: &lock.holding, deleteHeld: &deleteHeld,
	}
	lock.beforeRelease = func() {
		_, err := os.Stat(xmlPath)
		copyGoneAtRelease = os.IsNotExist(err)
	}
	cleanup := func() error {
		cleanupHeld = lock.holding
		timeline = append(timeline, "cleanup")
		return nil
	}
	if err := UninstallNodeService(ServiceUninstallOptions{
		Goos: "windows", DataDir: dataDir, Runner: runner,
		ConfigPath: configPath, LockAcquire: lock.acquire, Cleanup: cleanup,
	}); err != nil {
		t.Fatal(err)
	}
	if !deleteHeld || !cleanupHeld || !copyGoneAtRelease {
		t.Fatalf("held window incomplete deleteHeld=%v cleanupHeld=%v copyGone=%v timeline=%v",
			deleteHeld, cleanupHeld, copyGoneAtRelease, timeline)
	}
	want := []string{"/Query", "/Query", "/End", "lock-acquire", "/Query", "/Delete", "cleanup", "lock-release"}
	if !reflect.DeepEqual(timeline, want) {
		t.Fatalf("timeline=%v want=%v", timeline, want)
	}
}

// 锁内重查失败必须 release 且不上 /Delete。改坏为重查失败仍删除或漏 release 变红。
func TestUninstallWindowsRequeryFailureReleasesLock(t *testing.T) {
	configPath := `C:\Users\alice\AppData\Local\aru\node\node.json`
	dataDir := t.TempDir()
	xmlPath := filepath.Join(dataDir, goldenWindowsTaskName+".task.xml")
	if err := os.WriteFile(xmlPath, []byte("definition"), 0o600); err != nil {
		t.Fatal(err)
	}
	lock := &unlockWaitLock{}
	runner := &uninstallRunner{
		tasks:     map[string][]byte{goldenWindowsTaskName: ownedWindowsTaskDefinition(t, configPath, dataDir)},
		failQuery: 3,
	}
	err := UninstallNodeService(ServiceUninstallOptions{
		Goos: "windows", DataDir: dataDir, Runner: runner,
		ConfigPath: configPath, LockAcquire: lock.acquire,
	})
	if err == nil {
		t.Fatal("expected requery failure")
	}
	if uninstallSawDelete(runner.calls) {
		t.Fatalf("/Delete issued after requery failure: %+v", runner.calls)
	}
	if lock.calls != 1 {
		t.Fatalf("lock acquire calls=%d, want 1", lock.calls)
	}
	if lock.holding {
		t.Fatal("lock not released after requery failure")
	}
	if _, statErr := os.Stat(xmlPath); statErr != nil {
		t.Fatalf("copy removed after requery failure: %v", statErr)
	}
}

func TestUninstallNodeServiceNoDefinitionDoesNotRunCommands(t *testing.T) {
	runner := &uninstallRunner{}
	if err := UninstallNodeService(ServiceUninstallOptions{Goos: "linux", HomeDir: t.TempDir(), Runner: runner}); err != nil {
		t.Fatal(err)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("commands=%+v want none", runner.calls)
	}
}

func TestUninstallNodeServiceCommandFailureKeepsDefinition(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".config", "systemd", "user", nodeServiceName+".service")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("unit"), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := &uninstallRunner{fail: 1}
	if err := UninstallNodeService(ServiceUninstallOptions{Goos: "linux", HomeDir: home, Runner: runner}); err == nil {
		t.Fatal("expected systemctl failure")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("definition removed after failed stop: %v", err)
	}
}
