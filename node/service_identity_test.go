package node

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// R3-B 身份测试：真实路径身份贯穿锁和任务派生。Linux 经注入 resolver 模拟
// Windows 句柄最终路径（GetFinalPathNameByHandle + NumberOfLinks），不要求
// 真实 C: 文件；非 Windows 生产行为不变（纯字符串规范化，保留大小写）。

func withIdentityResolver(t *testing.T, fn func(string) (string, error)) func() {
	t.Helper()
	prev := windowsInstallIdentityResolver
	windowsInstallIdentityResolver = fn
	return func() { windowsInstallIdentityResolver = prev }
}

// TestWindowsInstallIdentityPreservesCase 锁死保留大小写哈希：不同真实大小写
// 是不同任务；改回 ToLower 会把两者折叠成同一名字而变红。
func TestWindowsInstallIdentityPreservesCase(t *testing.T) {
	a, err := WindowsNodeTaskName(`C:\Users\alice\AppData\Local\aru\node\node.json`)
	if err != nil {
		t.Fatal(err)
	}
	b, err := WindowsNodeTaskName(`c:\users\ALICE\appdata\local\aru\NODE\node.json`)
	if err != nil {
		t.Fatal(err)
	}
	if a == b {
		t.Fatalf("case-preserved identity folded %q and cased spelling to %s", a, a)
	}
	if a != "aru-node-caf158252e71ef1d" || b != "aru-node-363bb83860d3fc55" {
		t.Fatalf("vectors drifted: a=%s b=%s", a, b)
	}
}

// TestWindowsInstallIdentityResolverUnifiesSpellings 同一文件的大小写不同拼写
// 经 resolver 归一到同一真实大小写身份：改坏 resolver 直通（不用注入值）会红。
func TestWindowsInstallIdentityResolverUnifiesSpellings(t *testing.T) {
	restore := withIdentityResolver(t, func(p string) (string, error) {
		// 模拟句柄最终路径：任意拼写归一到真实大小写。
		norm, err := normalizeWindowsConfigPath(p)
		if err != nil {
			return "", err
		}
		if strings.EqualFold(norm, `\users\alice\appdata\local\aru\node\node.json`) ||
			strings.HasSuffix(strings.ToLower(norm), `\aru\node\node.json`) {
			return `C:\Users\alice\AppData\Local\aru\node\node.json`, nil
		}
		return norm, nil
	})
	defer restore()
	a, err := ResolveWindowsInstallIdentity(`c:\users\ALICE\appdata\local\aru\node\node.json`)
	if err != nil {
		t.Fatal(err)
	}
	b, err := ResolveWindowsInstallIdentity(`C:\Users\alice\AppData\Local\aru\node\node.json`)
	if err != nil {
		t.Fatal(err)
	}
	if a != b || a != `C:\Users\alice\AppData\Local\aru\node\node.json` {
		t.Fatalf("resolver did not unify spellings: a=%q b=%q", a, b)
	}
	ta, _ := WindowsNodeTaskName(a)
	tb, _ := WindowsNodeTaskName(b)
	if ta != tb {
		t.Fatalf("unified identity hashed to different tasks: %s vs %s", ta, tb)
	}
}

// TestWindowsInstallIdentityHardLinkRejected 模拟多硬链接：resolver 返回
// windows-install-identity-invalid，Verify 与 join 守卫在副作用前拒绝。
func TestWindowsInstallIdentityHardLinkRejected(t *testing.T) {
	restore := withIdentityResolver(t, func(p string) (string, error) {
		return "", errors.New("windows-install-identity-invalid: C:\\x\\node.json has 2 hard links; refusing aliased install identity")
	})
	defer restore()
	if _, err := ResolveWindowsInstallIdentity(`C:\x\node.json`); err == nil ||
		!strings.Contains(err.Error(), "windows-install-identity-invalid") {
		t.Fatalf("hardlink identity must fail loud with windows-install-identity-invalid, got %v", err)
	}
	runner := &windowsXMLRunner{}
	if _, err := VerifyWindowsTaskOwnership(runner, `C:\x\node.json`); err == nil ||
		!strings.Contains(err.Error(), "windows-install-identity-invalid") {
		t.Fatalf("Verify must surface hardlink rejection, got %v", err)
	}
	opts := JoinOptions{
		Addrs: []string{"https://probe.invalid"}, Pin: "p", PairingID: "id", Secret: "s",
		DeviceName: "d", Offered: []string{"echo"}, DataDir: t.TempDir(),
		Platform: "windows", Runner: runner,
		LockAcquire: func(string, time.Time) (func() error, error) {
			t.Fatal("lock must not be acquired after identity rejection")
			return nil, nil
		},
		PollInterval: time.Millisecond, PollDeadline: time.Second,
	}
	if _, err := Join(opts); err == nil || !strings.Contains(err.Error(), "windows-install-identity-invalid") {
		t.Fatalf("Join guard must reject hardlink before redeem/lock, got %v", err)
	}
}

// TestWindowsInstallIdentityResolverErrorFailsLoud resolver 故障一律 fail loud，
// 不回退原输入：改坏回退分支会让本用例拿到任务名而不报错。
func TestWindowsInstallIdentityResolverErrorFailsLoud(t *testing.T) {
	restore := withIdentityResolver(t, func(string) (string, error) {
		return "", errors.New("windows-install-identity-invalid: unsupported final path prefix")
	})
	defer restore()
	if _, err := VerifyWindowsTaskOwnership(&windowsXMLRunner{}, `C:\x\node.json`); err == nil ||
		!strings.Contains(err.Error(), "windows-install-identity-invalid") {
		t.Fatalf("resolver error must fail loud, got %v", err)
	}
}

// TestRequireWindowsIdentityFixedPointRejectsAlias 反解别名拼写非不动点拒绝：
// 系统 XML 记录 alias 拼写，resolver 归一到真实路径后不等即 fail loud。
func TestRequireWindowsIdentityFixedPointRejectsAlias(t *testing.T) {
	restore := withIdentityResolver(t, func(p string) (string, error) {
		norm, err := normalizeWindowsConfigPath(p)
		if err != nil {
			return "", err
		}
		if norm == `C:\alias\node.json` {
			return `C:\real\node.json`, nil
		}
		return norm, nil
	})
	defer restore()
	if _, err := RequireWindowsIdentityFixedPoint(`C:\alias\node.json`); err == nil ||
		!strings.Contains(err.Error(), "windows-install-identity-invalid") {
		t.Fatalf("aliased path must be rejected as non-fixed-point, got %v", err)
	}
	if _, err := RequireWindowsIdentityFixedPoint(`C:\real\node.json`); err != nil {
		t.Fatalf("canonical path must pass fixed-point, got %v", err)
	}
}

func TestRequireWindowsIdentityFixedPointStrictSlashRejected(t *testing.T) {
	// R3-B-R1 可证伪反例：resolver 把 C:/ 归一为 C:\，宽松 normalize 比较会接受，
	// 生产 Windows 严格 raw==canon 必须拒绝。改回 normRaw==canon 会让本用例通过而变红。
	restore := withIdentityResolver(t, func(p string) (string, error) {
		norm, err := normalizeWindowsConfigPath(p)
		if err != nil {
			return "", err
		}
		_ = norm
		return `C:\Users\alice\AppData\Local\aru\node\node.json`, nil
	})
	defer restore()
	if _, err := RequireWindowsIdentityFixedPoint(`C:/Users/alice/AppData/Local/aru/node/node.json`); err == nil ||
		!strings.Contains(err.Error(), "windows-install-identity-invalid") {
		t.Fatalf("slash spelling must be rejected under strict fixed-point, got %v", err)
	}
	if _, err := RequireWindowsIdentityFixedPoint(`C:\Users\alice\AppData\Local\aru\node\node.json`); err != nil {
		t.Fatalf("canonical spelling must pass strict fixed-point, got %v", err)
	}
}

// TestVerifyWindowsTaskOwnershipUsesResolverIdentity 生产调用者必须先过 resolver：
// resolver 计数证明派生任务名来自规范身份；改坏直调 WindowsNodeTaskName 会让
// 计数为 0 而变红。
func TestVerifyWindowsTaskOwnershipUsesResolverIdentity(t *testing.T) {
	calls := 0
	restore := withIdentityResolver(t, func(p string) (string, error) {
		calls++
		return normalizeWindowsConfigPath(p)
	})
	defer restore()
	cfg := `C:\Users\alice\AppData\Local\aru\node\node.json`
	taskName, err := WindowsNodeTaskName(cfg)
	if err != nil {
		t.Fatal(err)
	}
	def, err := WindowsTaskXML(ServiceSpec{ArUPath: `C:\Program Files\aru\aru.exe`, ConfigPath: cfg, DataDir: `C:\Users\alice\AppData\Local\aru\node`, User: `ARUNET\alice`})
	if err != nil {
		t.Fatal(err)
	}
	runner := &windowsXMLRunner{tasks: map[string][]byte{taskName: def}}
	owns, err := VerifyWindowsTaskOwnership(runner, cfg)
	if err != nil || !owns.Exists || owns.TaskName != taskName {
		t.Fatalf("Verify = %+v, %v; want task %s", owns, err, taskName)
	}
	if calls == 0 {
		t.Fatalf("VerifyWindowsTaskOwnership bypassed ResolveWindowsInstallIdentity")
	}
}

// TestJoinGuardResolvesBeforeLockAndRedeem resolver 在锁和 redeem 前：事件顺序
// 必须是 resolve → lock-probe → HTTP；改坏顺序（先取锁/先 redeem）会红。
func TestJoinGuardResolvesBeforeLockAndRedeem(t *testing.T) {
	var events []string
	restore := withIdentityResolver(t, func(p string) (string, error) {
		events = append(events, "resolve")
		// 模拟句柄最终路径：测试宿主返回宿主绝对路径——join 把解析结果用作
		// 取锁/写盘身份（R4-1），所以模拟值必须真的落在宿主磁盘上。
		return filepath.Clean(p), nil
	})
	defer restore()
	dir := t.TempDir()
	cfg := filepath.Join(dir, NodeConfigFilename)
	hits := newHitCounter()
	url, pin := newApprovedJoinServer(t, hits)
	lock := &joinLockFake{}
	lock.onAcquire = func(*joinLockFake) { events = append(events, "lock") }
	runner := &windowsXMLRunner{}
	result, err := Join(JoinOptions{
		Addrs: []string{url}, Pin: pin, PairingID: "probe", Secret: "probe",
		DeviceName: "probe", Offered: []string{"echo"}, DataDir: dir,
		Platform: "windows", NoService: true, Runner: runner, LockAcquire: lock.acquire,
		PollInterval: time.Millisecond, PollDeadline: time.Second,
	})
	if err != nil || result == nil {
		t.Fatalf("Join = %v, %v", result, err)
	}
	if hits.count("/v1/pair/redeem") != 1 {
		t.Fatalf("redeem count = %d, want 1", hits.count("/v1/pair/redeem"))
	}
	resolveIdx, lockIdx := -1, -1
	for i, e := range events {
		if e == "resolve" && resolveIdx < 0 {
			resolveIdx = i
		}
		if e == "lock" && lockIdx < 0 {
			lockIdx = i
		}
	}
	if resolveIdx < 0 || lockIdx < 0 || resolveIdx > lockIdx {
		t.Fatalf("resolver must run before lock: events=%v", events)
	}
	_ = cfg
}

// TestWindowsTaskTriggersEquivalentDetectsDrift 触发器漂移不得走 unchanged：
// 本地副本相同但系统间隔不同，必须 /Create /F 而非返回 unchanged。
func TestWindowsTaskTriggersEquivalentDetectsDrift(t *testing.T) {
	spec := ServiceSpec{ArUPath: `C:\Program Files\aru\aru.exe`, ConfigPath: `C:\Users\alice\AppData\Local\aru\node\node.json`, DataDir: `C:\Users\alice\AppData\Local\aru\node`, User: `ARUNET\alice`}
	desired, err := WindowsTaskXML(spec)
	if err != nil {
		t.Fatal(err)
	}
	systemText := string(decodeUTF16LE(t, desired))
	systemText = strings.Replace(systemText, "<Interval>PT1M</Interval>", "<Interval>PT5M</Interval>", 1)
	system := encodeWindowsTaskText(systemText)
	same, err := windowsTaskTriggersEquivalent(system, desired)
	if err != nil {
		t.Fatal(err)
	}
	if same {
		t.Fatalf("trigger drift PT1M vs PT5M must compare unequal")
	}
	same2, err := windowsTaskTriggersEquivalent(desired, desired)
	if err != nil || !same2 {
		t.Fatalf("identical triggers must compare equal: %v, %v", same2, err)
	}
}

// TestWindowsTaskXMLRejectsTrailingComment 根外注释/PI/DOCTYPE 一律拒绝：
// 改坏 validateWindowsTaskXML 的白名单会让本用例通过。
func TestWindowsTaskXMLRejectsTrailingComment(t *testing.T) {
	for _, data := range []string{
		"<Task/><!-- extra -->",
		"<Task/><?extra data?>",
		"<Task/><!DOCTYPE extra>",
	} {
		if err := validateWindowsTaskXML([]byte(data)); err == nil {
			t.Fatalf("trailing markup %q must be rejected", data)
		}
	}
	if err := validateWindowsTaskXML([]byte(`<?xml version="1.0"?><Task/>`)); err != nil {
		t.Fatalf("leading XML declaration must be allowed, got %v", err)
	}
}

// TestLinuxExplicitEnvPathRecovery preserves the damaged configuration until moved away.
func TestLinuxExplicitEnvPathRecovery(t *testing.T) {
	hits := newHitCounter()
	url, pin := newApprovedJoinServer(t, hits)
	dir := t.TempDir()
	path := filepath.Join(dir, NodeConfigFilename)
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	opts := JoinOptions{
		Addrs: []string{url}, Pin: pin, PairingID: "probe", Secret: "probe",
		DeviceName: "probe", Offered: []string{"echo"}, DataDir: dir,
		Platform: "linux", NoService: true, EnvPathSet: true, EnvPath: dir,
		PollInterval: time.Millisecond, PollDeadline: time.Second,
	}
	if _, err := Join(opts); err == nil || !strings.Contains(err.Error(), "node-config-damaged") {
		t.Fatalf("err=%v", err)
	}
	assertNoJoinHTTP(t, hits)
	if err := os.Rename(path, path+".damaged"); err != nil {
		t.Fatal(err)
	}
	result, err := Join(opts)
	if err != nil || result == nil {
		t.Fatalf("result=%v err=%v", result, err)
	}
	if hits.count("/v1/pair/redeem") != 1 || hits.count("/v1/pair/collect") != 1 {
		t.Fatal("redeem/collect must both fire once")
	}
	cfg, err := ReadNodeConfig(path)
	if err != nil || cfg.Path != dir {
		t.Fatalf("config=%+v err=%v", cfg, err)
	}
}

// TestStripWindowsFinalPrefixOnlyAcceptsDefinedPrefixes 未定义前缀一律拒绝。
func TestStripWindowsFinalPrefixOnlyAcceptsDefinedPrefixes(t *testing.T) {
	if _, err := stripWindowsFinalPrefix(`\\.\C:\x\node.json`); err == nil ||
		!strings.Contains(err.Error(), "windows-install-identity-invalid") {
		t.Fatalf("device prefix must be rejected, got %v", err)
	}
	got, err := stripWindowsFinalPrefix(`\\?\C:\x\node.json`)
	if err != nil || got != `C:\x\node.json` {
		t.Fatalf("drive prefix strip = %q, %v", got, err)
	}
	got, err = stripWindowsFinalPrefix(`\\?\UNC\server\share\node.json`)
	if err != nil || got != `\\server\share\node.json` {
		t.Fatalf("UNC prefix strip = %q, %v", got, err)
	}
}

// TestInstallWindowsTriggerDriftRepairsWithCreateF FINAL-P2 回归：本地副本与
// 期望相同但系统触发器漂移时不得返回 unchanged，必须 /Create /F 收敛；改坏
// triggers 比较（只比 Command/ArUPath/ConfigPath）会返回 unchanged 而变红。
func TestInstallWindowsTriggerDriftRepairsWithCreateF(t *testing.T) {
	spec, dir := hostSpec(t, `C:\Program Files\aru\aru.exe`, `C:\Users\alice\AppData\Local\aru\node\node.json`)
	wanted, err := WindowsTaskXML(spec)
	if err != nil {
		t.Fatal(err)
	}
	taskName, err := WindowsNodeTaskName(spec.ConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, taskName+".task.xml"), wanted, 0o600); err != nil {
		t.Fatal(err)
	}
	systemText := string(decodeUTF16LE(t, wanted))
	systemText = strings.Replace(systemText, "<Interval>PT1M</Interval>", "<Interval>PT5M</Interval>", 1)
	runner := &windowsXMLRunner{tasks: map[string][]byte{taskName: encodeWindowsTaskText(systemText)}}
	result, err := InstallNodeService(ServiceInstallOptions{
		ArUPath: spec.ArUPath, ConfigPath: spec.ConfigPath, DataDir: dir,
		Goos: "windows", User: spec.User, Runner: runner,
	})
	if err != nil || result.Status != ServiceReplaced {
		t.Fatalf("trigger drift must /Create /F, got %+v err %v", result, err)
	}
	calls := runner.recorded()
	if len(calls) != 4 || calls[2][1] != "/Create" || calls[2][2] != "/F" {
		t.Fatalf("trigger drift was not repaired with /Create /F: %v", calls)
	}
}
