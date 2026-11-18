package node

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestJoinSelfCheckWindowsNonInteractiveRejects Windows 自检：Session 0 /
// 非交互会话 / 会话探测失败都直接报 join-requires-interactive-session。
// 改坏 Interactive 判定或吞掉探测错误，本测试变红。
func TestJoinSelfCheckWindowsNonInteractiveRejects(t *testing.T) {
	cases := []struct {
		name    string
		session func() (sessionState, error)
	}{
		{"session 0", func() (sessionState, error) { return sessionState{ID: 0, Interactive: false}, nil }},
		{"non-interactive session", func() (sessionState, error) { return sessionState{ID: 4, Interactive: false}, nil }},
		{"probe error", func() (sessionState, error) { return sessionState{}, errors.New("wts query failed") }},
	}
	for _, tc := range cases {
		err := runJoinSelfChecks(joinSelfCheckDeps{
			goos: "windows", goarch: "amd64", windowsBuild: func() uint32 { return 17763 }, session: tc.session,
		}, nil)
		if err == nil || !strings.Contains(err.Error(), "join-requires-interactive-session") {
			t.Fatalf("%s: err = %v, want join-requires-interactive-session", tc.name, err)
		}
	}
}

// TestJoinSelfCheckWindowsInteractivePasses 交互会话通过且无输出。
func TestJoinSelfCheckWindowsInteractivePasses(t *testing.T) {
	var out strings.Builder
	err := runJoinSelfChecks(joinSelfCheckDeps{
		goos: "windows", goarch: "amd64", windowsBuild: func() uint32 { return 17763 },
		session: func() (sessionState, error) { return sessionState{ID: 3, Interactive: true}, nil },
	}, &out)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("interactive windows should print nothing, got %q", out.String())
	}
}

// TestJoinSelfCheckWindowsBuildMinimum Windows 10 1809 的 build 号是最低边界：
// 17134 fail fast，17763 通过。改坏比较方向或边界值，本测试变红。
func TestJoinSelfCheckWindowsBuildMinimum(t *testing.T) {
	for _, tc := range []struct {
		name    string
		build   uint32
		wantErr bool
	}{
		{name: "below minimum", build: 17134, wantErr: true},
		{name: "minimum", build: 17763},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := runJoinSelfChecks(joinSelfCheckDeps{
				goos: "windows", goarch: "amd64", windowsBuild: func() uint32 { return tc.build },
				session: func() (sessionState, error) { return sessionState{ID: 3, Interactive: true}, nil },
			}, nil)
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "Windows 10 1809 or higher") {
					t.Fatalf("err = %v, want minimum-Windows-build error", err)
				}
			} else if err != nil {
				t.Fatalf("build %d should pass: %v", tc.build, err)
			}
		})
	}
}

// TestJoinSelfCheckNonWindowsSkipsSessionProbe 非 Windows 平台不做会话探测：
// 探测函数注入成会炸的实现也不被调用。改坏平台分派，本测试变红。
func TestJoinSelfCheckNonWindowsSkipsSessionProbe(t *testing.T) {
	explode := func() (sessionState, error) {
		t.Fatal("session probe called on non-windows")
		return sessionState{}, errors.New("probe must not be called")
	}
	for _, goos := range []string{"darwin", "linux"} {
		if err := runJoinSelfChecks(joinSelfCheckDeps{
			goos: goos, goarch: "amd64",
			windowsBuild: func() uint32 { t.Fatalf("Windows build probe called on %s", goos); return 0 },
			session:      explode,
			darwinManagerName: func() ([]byte, error) {
				if goos != "darwin" {
					t.Fatalf("darwin manager probe called on %s", goos)
				}
				return []byte("Aqua\n"), nil
			},
		}, nil); err != nil {
			t.Fatalf("%s: err = %v", goos, err)
		}
	}
}

// TestJoinSelfCheckWindowsARM64WarnsOnce ARM64：打印一次未验证提示、流程
// 继续。改坏提示内容或重复打印，本测试变红。
func TestJoinSelfCheckWindowsARM64WarnsOnce(t *testing.T) {
	var out strings.Builder
	err := runJoinSelfChecks(joinSelfCheckDeps{
		goos: "windows", goarch: "arm64", windowsBuild: func() uint32 { return 17763 },
		session: func() (sessionState, error) { return sessionState{ID: 2, Interactive: true}, nil },
	}, &out)
	if err != nil {
		t.Fatalf("arm64 warning must not fail join: %v", err)
	}
	if got := out.String(); strings.Count(got, "未验证") != 1 {
		t.Fatalf("arm64 warning count = %d in %q", strings.Count(got, "未验证"), got)
	}
}

// TestJoinNonInteractiveSessionFailsBeforeRedeem 行为验收 3：注入「Windows
// 非交互会话」后 Join 在兑换前报错退出，网关 redeem/collect 零命中，不写
// 任何文件。改坏自检与兑换的顺序，本测试变红。
func TestJoinNonInteractiveSessionFailsBeforeRedeem(t *testing.T) {
	hits := newHitCounter()
	urlStr, pin := newApprovedJoinServer(t, hits)
	dir := t.TempDir()
	_, err := Join(JoinOptions{
		Addrs: []string{urlStr}, Pin: pin, PairingID: "p_s0", Secret: "s_s0",
		DeviceName: "s0-dev", Offered: []string{"echo"}, DataDir: dir,
		PollInterval: time.Millisecond, PollDeadline: time.Second,
		SelfCheckDeps: &joinSelfCheckDeps{
			goos: "windows", goarch: "amd64", windowsBuild: func() uint32 { return 17763 },
			session: func() (sessionState, error) { return sessionState{ID: 0, Interactive: false}, nil },
		},
	})
	if err == nil || !strings.Contains(err.Error(), "join-requires-interactive-session") {
		t.Fatalf("err = %v, want join-requires-interactive-session", err)
	}
	if hits.count("/v1/pair/redeem") != 0 || hits.count("/v1/pair/collect") != 0 {
		t.Fatalf("redeem=%d collect=%d, gateway must see zero requests", hits.count("/v1/pair/redeem"), hits.count("/v1/pair/collect"))
	}
	if _, statErr := os.Stat(filepath.Join(dir, NodeConfigFilename)); !os.IsNotExist(statErr) {
		t.Fatalf("node.json written before redeem: %v", statErr)
	}
}

// TestJoinWindowsARM64WarnsButContinues 行为验收 3（ARM64）：注入 ARM64
// 自检后 Join 走完全流程、提示恰好一次，退出码不受影响。
func TestJoinWindowsARM64WarnsButContinues(t *testing.T) {
	hits := newHitCounter()
	urlStr, pin := newApprovedJoinServer(t, hits)
	dir := t.TempDir()
	var out strings.Builder
	_, err := Join(JoinOptions{
		Addrs: []string{urlStr}, Pin: pin, PairingID: "p_arm", Secret: "s_arm",
		DeviceName: "arm-dev", Offered: []string{"echo"}, DataDir: dir,
		PollInterval: time.Millisecond, PollDeadline: time.Second,
		Out: &out, NoService: true,
		SelfCheckDeps: &joinSelfCheckDeps{
			goos: "windows", goarch: "arm64", windowsBuild: func() uint32 { return 17763 },
			session: func() (sessionState, error) { return sessionState{ID: 1, Interactive: true}, nil },
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := out.String(); strings.Count(got, "未验证") != 1 {
		t.Fatalf("arm64 warning count = %d in %q", strings.Count(got, "未验证"), got)
	}
	if hits.count("/v1/pair/redeem") != 1 || hits.count("/v1/pair/collect") != 1 {
		t.Fatalf("redeem=%d collect=%d, join must proceed after the arm64 warning", hits.count("/v1/pair/redeem"), hits.count("/v1/pair/collect"))
	}
}
