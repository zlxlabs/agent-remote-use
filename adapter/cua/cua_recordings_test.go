package cua

// Mac 真机录制（testdata/macos-0.41.2/）回放、白名单 schema 对齐与
// 归还确认测试。形状依据与来源见 testdata/README.md；helper
// （withSession/newAdapter/writeScript）在同包 cua_test.go。

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// replayScript 生成回放 testdata/macos-0.41.2/ 用例的假 CLI：stdout/stderr
// 原文 cat 真实录制文件，退出码取自同名 .rc 文件。
func replayScript(t *testing.T, caseName string) string {
	t.Helper()
	dir := "testdata/macos-0.41.2"
	stdout := filepath.Join(dir, caseName+".out.json")
	if _, err := os.Stat(stdout); err != nil {
		stdout = filepath.Join(dir, caseName+".out")
		if _, err := os.Stat(stdout); err != nil {
			t.Fatalf("recording %s has neither .out.json nor .out", caseName)
		}
	}
	stderr := filepath.Join(dir, caseName+".err")
	rc := filepath.Join(dir, caseName+".rc")
	return "cat " + stdout + "\n" +
		"[ -f " + stderr + " ] && cat " + stderr + " >&2\n" +
		"exit $(cat " + rc + ")\n"
}

// exitErr 造一个携带指定退出码的真实 *exec.ExitError，供注入 execer 用。
func exitErr(code int) error {
	return exec.Command("sh", "-c", "exit "+strconv.Itoa(code)).Run()
}

// TestInvokeReplaysMacRecordings 用 Mac 真机录制的退出码与 stdout 回放错误
// 映射：refusal.code、顶层 code、纯文本 stdout 各自映射到卡面要求的错误码；
// 返回给调用方的错误信息只带上游 code 和 hint，不带 refusal.message 原文。
func TestInvokeReplaysMacRecordings(t *testing.T) {
	cases := []struct {
		name       string
		caseName   string
		tool       string
		params     map[string]any
		wantCode   string
		wantSub    []string
		wantAbsent []string
	}{
		{
			name: "invalid_arguments maps BAD_REQUEST", caseName: "bad_field",
			tool: "list_windows", params: map[string]any{"pid": 78885},
			wantCode:   proto.BAD_REQUEST,
			wantSub:    []string{"invalid_arguments", "hint: An argument is missing, misspelled or the wrong type"},
			wantAbsent: []string{"unknown argument bogus", "accepted: app, on_screen_only, pid"},
		},
		{
			name: "stale_element_token maps BAD_REQUEST", caseName: "bad_token",
			tool: "click", params: map[string]any{"element_token": "s00000001:1"},
			wantCode:   proto.BAD_REQUEST,
			wantSub:    []string{"stale_element_token", "hint: That element_token comes from an older read"},
			wantAbsent: []string{"cannot be attributed to a pid"},
		},
		{
			name: "mac set_value rejects delivery_mode as BAD_REQUEST", caseName: "set_value",
			tool: "set_value", params: map[string]any{"value": "x", "element_token": "s00000001:1", "delivery_mode": "background"},
			wantCode:   proto.BAD_REQUEST,
			wantSub:    []string{"invalid_arguments", "hint: An argument is missing"},
			wantAbsent: []string{"unknown argument delivery_mode"},
		},
		{
			name: "window_id_not_found maps NOT_FOUND", caseName: "no_window",
			tool: "get_window_state", params: map[string]any{"pid": 78885, "window_id": 1},
			wantCode: proto.NOT_FOUND,
			wantSub:  []string{"window_id_not_found", "hint: No window matches that target now"},
		},
		{
			name: "unwritable screenshot path is plain text", caseName: "shot_badpath",
			tool: "get_window_state", params: map[string]any{"pid": 78885, "window_id": 1},
			wantCode:   proto.TOOL_UNAVAILABLE,
			wantSub:    []string{"exit=1"},
			wantAbsent: []string{"No content produced"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a, err := New(Config{Bin: writeScript(t, replayScript(t, c.caseName)), Version: "0.41.2"}, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			_, invokeErr := a.Invoke(c.tool, withSession("aru-l1", c.params))
			if !proto.Is(invokeErr, c.wantCode) {
				t.Fatalf("err=%v want %s", invokeErr, c.wantCode)
			}
			for _, sub := range c.wantSub {
				if !strings.Contains(invokeErr.Error(), sub) {
					t.Fatalf("err=%v want substring %q", invokeErr, sub)
				}
			}
			for _, sub := range c.wantAbsent {
				if strings.Contains(invokeErr.Error(), sub) {
					t.Fatalf("err=%v must not contain %q", invokeErr, sub)
				}
			}
		})
	}
}

// TestInvokeReplaysSuccessRecordings 回放退出码 0 的真实录制：stdout 原样作为
// 成功结果返回，不改写；effect=unverifiable 也是成功退出，照常返回（形状来自
// issue #65 真机实测：后台点标题栏按钮返回 effect=unverifiable、route=accessibility）。
func TestInvokeReplaysSuccessRecordings(t *testing.T) {
	cases := []struct {
		name     string
		caseName string
		tool     string
		params   map[string]any
	}{
		{"type_text confirmed", "type_text", "type_text", map[string]any{"text": "hi"}},
		{"press_key confirmed", "press_key", "press_key", map[string]any{"key": "return"}},
		{"list_windows", "list_windows", "list_windows", nil},
		{"list_apps", "list_apps", "list_apps", nil},
		{"gws elements tree without screenshot", "gws_tree", "get_window_state", map[string]any{"pid": 1, "window_id": 1, "include_screenshot": false, "tree_format": "elements"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a, err := New(Config{Bin: writeScript(t, replayScript(t, c.caseName)), Version: "0.41.2"}, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			out, invokeErr := a.Invoke(c.tool, withSession("aru-l1", c.params))
			if invokeErr != nil {
				t.Fatalf("err=%v", invokeErr)
			}
			want, err := os.ReadFile(filepath.Join("testdata", "macos-0.41.2", c.caseName+".out.json"))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(out, want) {
				t.Fatalf("out=%s want recording bytes %s", out, want)
			}
		})
	}
	t.Run("unverifiable returned as-is", func(t *testing.T) {
		raw := []byte("{\"effect\":\"unverifiable\",\"route\":\"accessibility\"}\n")
		a := newAdapter(t, Config{}, func([]string) ([]byte, error) { return raw, nil })
		out, err := a.Invoke("click", withSession("aru-l1", map[string]any{"element_token": "s00000001:1"}))
		if err != nil {
			t.Fatalf("err=%v", err)
		}
		if !bytes.Equal(out, raw) {
			t.Fatalf("out=%s want raw", out)
		}
	})
}

// macInputSchema 从 describe_<action>.out 录制解析 input_schema JSON。
func macInputSchema(t *testing.T, action string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "macos-0.41.2", "describe_"+action+".out"))
	if err != nil {
		t.Fatal(err)
	}
	const marker = "input_schema:\n"
	i := bytes.Index(b, []byte(marker))
	if i < 0 {
		t.Fatalf("describe_%s.out has no input_schema", action)
	}
	var schema map[string]any
	if err := json.Unmarshal(b[i+len(marker):], &schema); err != nil {
		t.Fatalf("describe_%s.out input_schema: %v", action, err)
	}
	return schema
}

// TestWhitelistMatchesMacSchema 按真机 describe 录制核对白名单：与 Mac schema
// 共有的参数类型和枚举必须一致。白名单是跨平台并集：Mac 没有的参数
// （set_value.delivery_mode）保留，由上游返回 invalid_arguments（映射
// BAD_REQUEST，回放见 TestInvokeReplaysMacRecordings）。
func TestWhitelistMatchesMacSchema(t *testing.T) {
	names := make([]string, 0, len(actions))
	for name := range actions {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		schema := macInputSchema(t, name)
		if schema["type"] != "object" {
			t.Fatalf("%s schema type=%v", name, schema["type"])
		}
		properties, ok := schema["properties"].(map[string]any)
		if !ok {
			t.Fatalf("%s schema has no properties", name)
		}
		spec := actions[name]
		params := make([]string, 0, len(spec.params))
		for param := range spec.params {
			params = append(params, param)
		}
		slices.Sort(params)
		for _, param := range params {
			ps := spec.params[param]
			up, ok := properties[param].(map[string]any)
			if !ok {
				if param == "delivery_mode" && name == "set_value" {
					continue
				}
				t.Errorf("%s.%s absent from mac schema and not a documented union param", name, param)
				continue
			}
			if up["type"] != ps.kind {
				t.Errorf("%s.%s mac type=%v want %s", name, param, up["type"], ps.kind)
			}
			if len(ps.enum) > 0 {
				rawEnum, _ := up["enum"].([]any)
				got := make([]string, 0, len(rawEnum))
				for _, v := range rawEnum {
					s, _ := v.(string)
					got = append(got, s)
				}
				if !slices.Equal(got, ps.enum) {
					t.Errorf("%s.%s mac enum=%v want %v", name, param, got, ps.enum)
				}
			}
		}
	}
}

// TestCleanupSession 归还确认：end_session 幂等，退出 0 且 active:false 才算
// 清理完成；session_cleanup_pending 在 10 秒内有界重确认（可注入时钟与暂停
// 点，测试不真睡），超时返回错误进现有隔离；pending 形状以外的失败立即返回。
func TestCleanupSession(t *testing.T) {
	t.Run("end_session argv", func(t *testing.T) {
		var seen [][]string
		a := newAdapter(t, Config{Socket: "/tmp/cua.sock"}, func(argv []string) ([]byte, error) {
			seen = append(seen, argv)
			return []byte(`{"session":"aru-l1","active":false}`), nil
		})
		if err := a.CleanupSession("l1", "desktop:cua"); err != nil {
			t.Fatal(err)
		}
		if len(seen) != 1 {
			t.Fatalf("argv=%v", seen)
		}
		want := []string{"call", "end_session", `{"session":"aru-l1"}`, "--socket", "/tmp/cua.sock"}
		if !slices.Equal(seen[0], want) {
			t.Fatalf("argv=%q want %q", seen[0], want)
		}
	})
	t.Run("success replays recording", func(t *testing.T) {
		raw, err := os.ReadFile(filepath.Join("testdata", "macos-0.41.2", "end_session.out.json"))
		if err != nil {
			t.Fatal(err)
		}
		a := newAdapter(t, Config{}, func([]string) ([]byte, error) { return raw, nil })
		if err := a.CleanupSession("l1", "desktop:cua"); err != nil {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("non-daemon exit one failures remain failures", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			caseName string
			wantCode string
		}{
			{name: "refusal", caseName: "bad_field", wantCode: proto.BAD_REQUEST},
			{name: "plain text", caseName: "shot_badpath", wantCode: proto.TOOL_UNAVAILABLE},
		} {
			t.Run(tc.name, func(t *testing.T) {
				bin := writeScript(t, replayScript(t, tc.caseName))
				a, err := New(Config{Bin: bin, Version: "0.41.2"}, t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				err = a.CleanupSession("l1", "desktop:cua")
				if !proto.Is(err, tc.wantCode) || strings.Contains(err.Error(), "upstream_code=daemon_not_running") {
					t.Fatalf("CleanupSession() error=%v want %s without daemon mapping", err, tc.wantCode)
				}
			})
		}
	})
	t.Run("daemon prefix alone is insufficient", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body string
			code string
		}{
			{name: "stdout is not empty", body: "printf 'unexpected stdout'\nprintf 'Cua Driver daemon is not running on /private/path\\n' >&2\nexit 1", code: proto.TOOL_UNAVAILABLE},
			{name: "exit code is not one", body: "printf 'Cua Driver daemon is not running on /private/path\\n' >&2\nexit 2", code: proto.BAD_REQUEST},
		} {
			t.Run(tc.name, func(t *testing.T) {
				a, err := New(Config{Bin: writeScript(t, tc.body), Version: "0.41.2"}, t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				err = a.CleanupSession("l1", "desktop:cua")
				if !proto.Is(err, tc.code) || strings.Contains(err.Error(), "upstream_code=daemon_not_running") || strings.Contains(err.Error(), "/private/path") {
					t.Fatalf("CleanupSession() error=%v want %s, no daemon mapping or stderr leak", err, tc.code)
				}
			})
		}
	})
	t.Run("pending twice then confirmed", func(t *testing.T) {
		var seen [][]string
		calls := 0
		base := time.Now()
		elapsed := time.Duration(0)
		a := newAdapter(t, Config{}, nil)
		a.execer = func(_ string, argv []string) ([]byte, error) {
			seen = append(seen, argv)
			calls++
			if calls <= 2 {
				return []byte(`{"code":"session_cleanup_pending","cleanup_in_progress":true,"cleanup_complete":false,"failed_hooks":[],"session":"aru-l1"}`), exitErr(1)
			}
			return []byte(`{"session":"aru-l1","active":false}`), nil
		}
		a.now = func() time.Time { return base.Add(elapsed) }
		a.pause = func(d time.Duration) { elapsed += d }
		if err := a.CleanupSession("l1", "desktop:cua"); err != nil {
			t.Fatalf("err=%v", err)
		}
		if calls != 3 {
			t.Fatalf("calls=%d want 3", calls)
		}
		for i, argv := range seen {
			want := []string{"call", "end_session", `{"session":"aru-l1"}`}
			if !slices.Equal(argv, want) {
				t.Fatalf("call %d argv=%q want %q", i, argv, want)
			}
		}
	})
	t.Run("persistent pending times out and errors", func(t *testing.T) {
		calls := 0
		base := time.Now()
		elapsed := time.Duration(0)
		a := newAdapter(t, Config{}, nil)
		a.execer = func(string, []string) ([]byte, error) {
			calls++
			return []byte(`{"code":"session_cleanup_pending","cleanup_in_progress":true,"cleanup_complete":false,"failed_hooks":[],"session":"aru-l1"}`), exitErr(1)
		}
		a.now = func() time.Time { return base.Add(elapsed) }
		a.pause = func(d time.Duration) { elapsed += d }
		err := a.CleanupSession("l1", "desktop:cua")
		if !proto.Is(err, proto.TOOL_UNAVAILABLE) {
			t.Fatalf("err=%v want TOOL_UNAVAILABLE", err)
		}
		if !strings.Contains(err.Error(), "session_cleanup_pending") {
			t.Fatalf("err=%v want upstream code", err)
		}
		if calls != 21 || elapsed != 10*time.Second {
			t.Fatalf("calls=%d elapsed=%v want 21 calls within 10s", calls, elapsed)
		}
	})
	t.Run("non-pending failure returns immediately", func(t *testing.T) {
		// 真 CLI 路径（run 内映射）：退出 1 且 stdout 不是 pending 形状，
		// 不进入确认循环。
		a, err := New(Config{Bin: writeScript(t, `exit 1`), Version: "0.41.2"}, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := a.CleanupSession("l1", "desktop:cua"); !proto.Is(err, proto.TOOL_UNAVAILABLE) {
			t.Fatalf("err=%v", err)
		}
	})
	t.Run("exit 0 without active is a shape break", func(t *testing.T) {
		calls := 0
		a := newAdapter(t, Config{}, nil)
		a.execer = func(string, []string) ([]byte, error) {
			calls++
			return []byte(`{"session":"aru-l1"}`), nil
		}
		if err := a.CleanupSession("l1", "desktop:cua"); !proto.Is(err, proto.INTERNAL) {
			t.Fatalf("err=%v", err)
		}
		if calls != 1 {
			t.Fatalf("calls=%d want 1", calls)
		}
	})
	t.Run("guards", func(t *testing.T) {
		a := newAdapter(t, Config{}, nil)
		if err := a.CleanupSession("l1", "browser:webbridge:work"); !proto.Is(err, proto.BAD_REQUEST) {
			t.Fatalf("err=%v", err)
		}
		if err := a.CleanupSession("l1", "desktop:agent-desktop"); !proto.Is(err, proto.BAD_REQUEST) {
			t.Fatalf("agent-desktop resource must not clean cua session: %v", err)
		}
		if err := a.CleanupSession("", "desktop:cua"); !proto.Is(err, proto.BAD_REQUEST) {
			t.Fatalf("err=%v", err)
		}
	})
}
