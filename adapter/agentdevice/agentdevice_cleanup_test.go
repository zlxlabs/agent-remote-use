package agentdevice

// CleanupSession 的测试：完成 condition 1-4（回收只认 claim store 两个视图）
// 用子进程假 CLI 回放真实录制字节；视图/ close 的损坏形状用 in-process
// execer 注入录制的最小编辑派生故障（0.21.37 的 device status 只录到过
// 成功形状，失败形状在 testdata 里不存在，见 applyFault）。
// 假上游基础设施（fakeStep/startFake）在 agentdevice_test.go，回放引擎在
// agentdevicefake 包；故障派生 agentdevicefake.ApplyFault 也被 in-process
// execer 注入共用。

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/adapter/agentdevice/agentdevicefake"
	"github.com/zlxlabs/agent-remote-use/adapter/agentdevice/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// --- 完成 condition 1-4：CleanupSession -------------------------------------

// TestCleanupSessionFake：close 线索不判定，结论只认 claim store 两个视图。
// 每条都是真实录制字节回放（session 名做占位替换）：
//  1. 50d no-daemon（rc=0 假绿）+ stale 视图仍有本 session claim → 错误；
//  2. 默认视图 claims:[]/hiddenStaleClaims:1 + stale 视图有本 session claim → 错误；
//  3. 36 SESSION_NOT_FOUND + 两视图皆无本 session claim → 成功；stale 有 claim → 错误；
//  4. 35 Closed + 两视图无 claim → 成功。
//
// 改坏 CleanupSession（比如以 close rc=0 判成功）会让 case 1/2 不再红；
// 多调 daemon stop / release --stale 会让调用序列断言红。
func TestCleanupSessionFake(t *testing.T) {
	statusCloseWant := []string{"close", "--session", leaseSess, "--udid", "UDIDTEST0001",
		"--json", "--daemon-transport", "socket", "--state-dir", "STATE"}
	statusDefaultWant := []string{"device", "status", "--udid", "UDIDTEST0001", "--json"}
	statusStaleWant := []string{"device", "status", "--stale", "--udid", "UDIDTEST0001", "--json"}
	cases := []struct {
		name       string
		steps      []fakeStep
		wantErr    bool
		checkCalls bool
	}{
		{
			name: "50d no-daemon green but stale claim remains",
			steps: []fakeStep{
				{Dir: "50d-close-no-daemon-startup-ceiling", Map: map[string]string{"aru-probe-x": leaseSess}},
				{Dir: "52-device-status-after-daemon-kill"},
				{Dir: "53-device-status-stale-orphan", Map: map[string]string{"aru-probe-4": leaseSess}},
			},
			wantErr: true,
		},
		{
			name: "hidden stale claim shows in stale view",
			steps: []fakeStep{
				{Dir: "35-close-success", Map: map[string]string{"aru-probe-1": leaseSess}},
				{Dir: "52-device-status-after-daemon-kill"},
				{Dir: "53-device-status-stale-orphan", Map: map[string]string{"aru-probe-4": leaseSess}},
			},
			wantErr: true,
		},
		{
			name: "36 clue + both views clean succeeds",
			steps: []fakeStep{
				{Dir: "36-close-again-session-not-found", Map: map[string]string{"aru-probe-1": leaseSess}},
				{Dir: "37-device-status-post-close"},
				{Dir: "33-device-status-stale"},
			},
		},
		{
			name: "36 clue + stale claim remains",
			steps: []fakeStep{
				{Dir: "36-close-again-session-not-found", Map: map[string]string{"aru-probe-1": leaseSess}},
				{Dir: "37-device-status-post-close"},
				{Dir: "53-device-status-stale-orphan", Map: map[string]string{"aru-probe-4": leaseSess}},
			},
			wantErr: true,
		},
		{
			name: "35 Closed + both views clean succeeds",
			steps: []fakeStep{
				{Dir: "35-close-success", Map: map[string]string{"aru-probe-1": leaseSess}},
				{Dir: "37-device-status-post-close"},
				{Dir: "33-device-status-stale"},
			},
			checkCalls: true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := startFake(t, c.steps)
			err := a.CleanupSession(leaseID, decl.Declaration.Resource)
			if c.wantErr {
				if err == nil {
					t.Fatal("CleanupSession succeeded, want error")
				}
				if !strings.Contains(err.Error(), "agentdevice-cleanup-claim-remains") {
					t.Fatalf("err=%v want literal agentdevice-cleanup-claim-remains", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("CleanupSession: %v", err)
			}
			caps := readCapture(t, a)
			if len(caps) != 3 {
				t.Fatalf("invocations=%d want exactly 3 (close, status, status --stale)", len(caps))
			}
			if c.checkCalls {
				for i, want := range [][]string{statusCloseWant, statusDefaultWant, statusStaleWant} {
					got := caps[i].Argv
					fix := make([]string, len(got))
					for j, s := range got {
						fix[j] = strings.Replace(s, a.cfg.StateDir, "STATE", 1)
					}
					if !slices.Equal(fix, want) {
						t.Fatalf("call %d argv=%q want %q", i, got, want)
					}
				}
			}
		})
	}
	t.Run("guards", func(t *testing.T) {
		calls := 0
		a := newStub(func(string, []string, []string) ([]byte, error) {
			calls++
			return nil, nil
		})
		if err := a.CleanupSession(leaseID, "desktop:cua"); !proto.Is(err, proto.BAD_REQUEST) {
			t.Fatalf("wrong resource err=%v want BAD_REQUEST", err)
		}
		if err := a.CleanupSession("", decl.Declaration.Resource); !proto.Is(err, proto.BAD_REQUEST) {
			t.Fatalf("empty lease err=%v want BAD_REQUEST", err)
		}
		if calls != 0 {
			t.Fatalf("fake CLI invoked %d times on guards, want 0", calls)
		}
	})
}

// TestCleanupSessionFaults：close 与两个视图的输出不可解析、claim 归属不明
// 一律返回错误交给隔离（失败形状在 testdata 里不存在，注入是录制的最小编辑
// 派生，见 applyFault）。改坏 claimSessions 的解析（比如把缺 owner 当无
// claim）会让 owner-session-not-string 子测试不再红；给 close 加重试会让
// close-output-not-json 子测试的 seen 计数红。
func TestCleanupSessionFaults(t *testing.T) {
	closeOK := recordingBytes(t, "35-close-success", "stdout")
	statusOK := recordingBytes(t, "37-device-status-post-close", "stdout")
	staleOK := recordingBytes(t, "33-device-status-stale", "stdout")
	adapter := func(closeOut []byte, closeRC int, statusOut, staleOut []byte) (*Adapter, *int) {
		seen := 0
		a := newStub(func(bin string, argv []string, env []string) ([]byte, error) {
			seen++
			switch {
			case argv[0] == "close":
				return closeOut, exitErr(closeRC)
			case slices.Contains(argv, "--stale"):
				return staleOut, nil
			default:
				return statusOut, nil
			}
		})
		return a, &seen
	}
	t.Run("close output not JSON", func(t *testing.T) {
		a, seen := adapter([]byte("garbage"), 0, statusOK, staleOK)
		err := a.CleanupSession(leaseID, decl.Declaration.Resource)
		if !proto.Is(err, proto.INTERNAL) {
			t.Fatalf("err=%v want INTERNAL", err)
		}
		if *seen != 1 {
			t.Fatalf("calls=%d want 1 (views must not be consulted after unparsable close)", *seen)
		}
	})
	t.Run("close killed rc 137", func(t *testing.T) {
		a, _ := adapter(recordingBytes(t, "44-wait-killed-cli", "stdout"), 137, statusOK, staleOK)
		if err := a.CleanupSession(leaseID, decl.Declaration.Resource); !proto.Is(err, proto.RESULT_UNKNOWN) {
			t.Fatalf("err=%v want RESULT_UNKNOWN", err)
		}
	})
	t.Run("default view truncated", func(t *testing.T) {
		a, _ := adapter(closeOK, 0, statusOK[:20], staleOK)
		if err := a.CleanupSession(leaseID, decl.Declaration.Resource); !proto.Is(err, proto.INTERNAL) {
			t.Fatalf("err=%v want INTERNAL", err)
		}
	})
	t.Run("stale view truncated", func(t *testing.T) {
		a, _ := adapter(closeOK, 0, statusOK, staleOK[:20])
		if err := a.CleanupSession(leaseID, decl.Declaration.Resource); !proto.Is(err, proto.INTERNAL) {
			t.Fatalf("err=%v want INTERNAL", err)
		}
	})
	t.Run("stale view success false envelope", func(t *testing.T) {
		// 36 的失败 envelope 充当 device status 的损坏形状（真实录制字节）
		a, _ := adapter(closeOK, 0, statusOK, recordingBytes(t, "36-close-again-session-not-found", "stdout"))
		if err := a.CleanupSession(leaseID, decl.Declaration.Resource); !proto.Is(err, proto.INTERNAL) {
			t.Fatalf("err=%v want INTERNAL", err)
		}
	})
	t.Run("owner session not a string is unattributable", func(t *testing.T) {
		a, _ := adapter(closeOK, 0, recordingBytes(t, "52-device-status-after-daemon-kill", "stdout"),
			agentdevicefake.ApplyFault(recordingBytes(t, "53-device-status-stale-orphan", "stdout"), "owner-session-not-string"))
		err := a.CleanupSession(leaseID, decl.Declaration.Resource)
		if !proto.Is(err, proto.INTERNAL) || !strings.Contains(err.Error(), "parsable owner") {
			t.Fatalf("err=%v want INTERNAL parsable owner", err)
		}
	})
}

// TestCleanupSessionSelectsTargetUDID：两个 ios target 时回收只核验本
// target 的 --udid。假 CLI 回放录制原样字节，argv 中 udid 由 Map 换成
// 本 target 值；场景只有本 target 的三步，另一 target 的 claim 残留不在
// 回放序列里——若回收误查另一 udid，假 CLI 会因未录制形状失败。改坏
// CleanupSession 用错 target 或遍历全部 target 会红。
func TestCleanupSessionSelectsTargetUDID(t *testing.T) {
	udidA := "UDID-A-MAPPED"
	udidB := "UDID-B-OTHER"
	dir := t.TempDir()
	udidMap := map[string]string{"<UDID>": udidA}
	lk := agentdevicefake.Start(t, agentdevicefake.Opts{
		Dir:        dir,
		Recordings: testdataDir,
		Udid:       "LAYOUT-UDID-UNUSED",
		StateDir:   filepath.Join(dir, "state"),
		Steps: []fakeStep{
			{Dir: "35-close-success", Map: map[string]string{"aru-probe-1": leaseSess, "<UDID>": udidA}},
			{Dir: "37-device-status-post-close", Map: udidMap},
			{Dir: "33-device-status-stale", Map: udidMap},
		},
	})
	host, err := New(Config{
		Bin: lk.Bin, StateDir: lk.StateDir, ClaimsDir: lk.ClaimsDir,
		Targets: []Target{
			{Resource: decl.ResourceIOSSim, Platform: platformIOS, Udid: udidA},
			{Resource: "ios-sim-b", Platform: platformIOS, Udid: udidB},
		},
	}, lk.Dir)
	if err != nil {
		t.Fatal(err)
	}
	a := host.Bind(decl.ResourceIOSSim)
	if err := a.CleanupSession(leaseID, decl.ResourceIOSSim); err != nil {
		t.Fatalf("CleanupSession: %v", err)
	}
	caps := readCapture(t, a)
	if len(caps) != 3 {
		t.Fatalf("invocations=%d want 3 (close + two views of this target only)", len(caps))
	}
	for i, cap := range caps {
		if !slices.Contains(cap.Argv, udidA) {
			t.Fatalf("call %d argv=%q missing this target udid %s", i, cap.Argv, udidA)
		}
		if slices.Contains(cap.Argv, udidB) {
			t.Fatalf("call %d argv=%q consulted other target udid", i, cap.Argv)
		}
	}
}
