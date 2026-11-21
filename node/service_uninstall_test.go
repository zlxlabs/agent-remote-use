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
	// tasks 模拟系统侧任务在册表：任务名 → 定义 XML；nil/缺省 = 不在册
	//（不在册错误形状对齐真实 schtasks：非零退出且输出含任务名）。
	tasks map[string][]byte
}

func (r *uninstallRunner) Run(name string, args ...string) ([]byte, error) {
	r.calls = append(r.calls, uninstallCommand{name: name, args: append([]string(nil), args...)})
	if r.events != nil {
		*r.events = append(*r.events, args[0])
	}
	if name == "schtasks" && len(args) >= 3 && args[0] == "/Query" && args[1] == "/TN" {
		if def, ok := r.tasks[args[2]]; ok && def != nil {
			return def, nil
		}
		return nil, fmt.Errorf("schtasks: exit status 1.\nERROR: The scheduled task \"%s\" does not exist.", args[2])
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
type unlockWaitLock struct {
	calls    int
	deadline time.Time
	held     bool
	events   *[]string
}

func (w *unlockWaitLock) acquire(dataDir string, deadline time.Time) (func() error, error) {
	w.calls++
	w.deadline = deadline
	if w.held {
		return nil, fmt.Errorf("acquire %s: %w", filepath.Join(dataDir, "node.lock"), errNodeLockHeldForTest)
	}
	if w.events != nil {
		*w.events = append(*w.events, "lock-acquire")
	}
	return func() error {
		if w.events != nil {
			*w.events = append(*w.events, "lock-release")
		}
		return nil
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

// windows 卸载三段：归属核验 → /End → 限时持锁 → 持锁 /Delete + 删派生名
// 副本。锁是唯一阳性退出证明；查询结论只决定是否发 /End。副本缺失（--no-
// service 或手工安装）时跳过 /Delete，材料清理交给调用方。改坏顺序（没拿
// 锁就 /Delete）、超时路径（fail loud 保留任务与材料）或吞 /Delete 失败，
// 本测试变红。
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
		{name: "schtasks", args: []string{"/Query", "/TN", "aru-node", "/XML"}},
		{name: "schtasks", args: []string{"/Query", "/TN", goldenWindowsTaskName, "/XML"}},
		{name: "schtasks", args: []string{"/End", "/TN", goldenWindowsTaskName}},
		{name: "schtasks", args: []string{"/Delete", "/F", "/TN", goldenWindowsTaskName}},
	}
	if !reflect.DeepEqual(runner.calls, want) {
		t.Fatalf("argv=%+v want=%+v", runner.calls, want)
	}
	if lock.calls != 1 || lock.deadline.IsZero() {
		t.Fatalf("lock acquire calls=%d deadline=%v, want exactly one bounded acquire", lock.calls, lock.deadline)
	}
	// 持锁窗口：/Delete 必须落在 acquire 与 release 之间——fake release 为
	// 空函数时这条顺序无法证明（#303 独立审查 F9）。改坏为拿锁前 /Delete
	// 或提前 release，时间线与期望不符变红。
	wantTimeline := []string{"/Query", "/Query", "/End", "lock-acquire", "/Delete", "lock-release"}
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

// 查询故障（错误输出不含任务名，如权限/RPC）在停阶段 fail loud：不能冒充
// 「任务不在册」跳过 /End。改坏 windowsTaskQueryMissing 的分态判据时变红。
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

// queryFailureRunner 让所有 schtasks 查询返回不含任务名的故障输出。
type queryFailureRunner struct{ calls int }

func (r *queryFailureRunner) Run(name string, args ...string) ([]byte, error) {
	r.calls++
	if name == "schtasks" && args[0] == "/Query" {
		return nil, errors.New("schtasks: access is denied to the remote Task Scheduler service")
	}
	return nil, nil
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
