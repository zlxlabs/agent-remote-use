package cua

// Windows 真机录制（testdata/windows-0.41.2/）回放测试：错误映射与成功
// 结果原样透传。形状依据与两平台差异见 testdata/README.md；helper
// （withSession/newAdapter/writeScript）在同包 cua_test.go，Mac 录制回放
// 见 cua_recordings_test.go。

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// replayWindowsScript 生成回放 testdata/windows-0.41.2/ 用例的假 CLI：
// stdout/stderr 原文 cat 真实录制文件，退出码取自同名 .rc 文件。
func replayWindowsScript(t *testing.T, caseName string) string {
	t.Helper()
	dir := "testdata/windows-0.41.2"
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

// TestInvokeReplaysWindowsRecordings 用 Windows 真机录制的退出码与 stdout
// 回放错误映射：纯文本 stdout 按前缀映射（窗口定位失败 NOT_FOUND、
// ValuePattern 不支持 BAD_REQUEST，两处是 Windows 与 Mac 的形状差异）；
// refusal JSON 与退出码 2 的映射与 Mac 一致。返回给调用方的错误信息只带
// 上游 code / 归一化代号与 hint，不带上游纯文本或 refusal.message 原文
// （可能含界面文字）。
func TestInvokeReplaysWindowsRecordings(t *testing.T) {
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
			// Windows 纯文本形状（Mac 是 window_id_not_found JSON）：映射
			// NOT_FOUND，归一化代号 window_not_found；录制里的 pid 4524 与
			// 提示原文都不得回传（调用方传的 window_id 是 1）。
			name: "plain text no window maps NOT_FOUND", caseName: "no_window",
			tool: "get_window_state", params: map[string]any{"pid": 1, "window_id": 1},
			wantCode:   proto.NOT_FOUND,
			wantSub:    []string{"window_not_found"},
			wantAbsent: []string{"No window with window_id", "4524", "list_windows({"},
		},
		{
			// Windows 纯文本形状：调用方选了不支持 ValuePattern 的元素，
			// 属选错目标，映射 BAD_REQUEST；原文（含 CheckBox 建议等界面
			// 文字）不回传。
			name: "plain text ValuePattern maps BAD_REQUEST", caseName: "set_value",
			tool: "set_value", params: map[string]any{"value": "x", "element_token": "s00000001:1"},
			wantCode:   proto.BAD_REQUEST,
			wantSub:    []string{"pattern_unsupported"},
			wantAbsent: []string{"does not implement ValuePattern", "CheckBox", "set_value: element"},
		},
		{
			// Windows 是 refusal JSON（Mac 是纯文本）：protected_resource_scope_invalid
			// 不在 BAD_REQUEST 白名单，按其他 refusal 映射 TOOL_UNAVAILABLE。
			name: "protected resource refusal maps TOOL_UNAVAILABLE", caseName: "shot_badpath",
			tool: "get_window_state", params: map[string]any{"pid": 1, "window_id": 1},
			wantCode:   proto.TOOL_UNAVAILABLE,
			wantSub:    []string{"protected_resource_scope_invalid"},
			wantAbsent: []string{"no existing ancestor"},
		},
		{
			name: "stale_element_token maps BAD_REQUEST", caseName: "bad_token",
			tool: "click", params: map[string]any{"element_token": "s00000001:1"},
			wantCode:   proto.BAD_REQUEST,
			wantSub:    []string{"stale_element_token"},
			wantAbsent: []string{"cannot be attributed to a pid"},
		},
		{
			name: "invalid_arguments maps BAD_REQUEST", caseName: "bad_field",
			tool: "list_windows", params: map[string]any{"pid": 1},
			wantCode:   proto.BAD_REQUEST,
			wantSub:    []string{"invalid_arguments"},
			wantAbsent: []string{"unknown argument bogus"},
		},
		{
			name: "exit 2 maps BAD_REQUEST", caseName: "bad_json",
			tool: "list_apps", params: nil,
			wantCode: proto.BAD_REQUEST,
			wantSub:  []string{"exit=2"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a, err := New(Config{Bin: writeScript(t, replayWindowsScript(t, c.caseName)), Version: "0.41.2"}, t.TempDir())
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

// TestInvokeReplaysWindowsSuccessRecordings 回放退出码 0 的 Windows 真实录制：
// stdout 原样作为成功结果返回，不改写不过滤——平台差异字段
// （list_windows 的 _legacy_windows、type_text 的 effect=unverifiable +
// route=synthetic_events、press_key 的 escalation）必须原样到达调用方。
func TestInvokeReplaysWindowsSuccessRecordings(t *testing.T) {
	cases := []struct {
		name     string
		caseName string
		tool     string
		params   map[string]any
	}{
		{"type_text unverifiable as-is", "type_text", "type_text", map[string]any{"text": "hi"}},
		{"press_key escalation as-is", "press_key", "press_key", map[string]any{"key": "return"}},
		{"list_windows legacy fields as-is", "list_windows", "list_windows", nil},
		{"list_apps", "list_apps", "list_apps", nil},
		{"gws elements tree without screenshot", "gws_tree", "get_window_state", map[string]any{"pid": 1, "window_id": 1, "include_screenshot": false, "tree_format": "elements"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a, err := New(Config{Bin: writeScript(t, replayWindowsScript(t, c.caseName)), Version: "0.41.2"}, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			out, invokeErr := a.Invoke(c.tool, withSession("aru-l1", c.params))
			if invokeErr != nil {
				t.Fatalf("err=%v", invokeErr)
			}
			want, err := os.ReadFile(filepath.Join("testdata", "windows-0.41.2", c.caseName+".out.json"))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(out, want) {
				t.Fatalf("out=%s want recording bytes %s", out, want)
			}
		})
	}
	t.Run("end_session cleanup replays recording", func(t *testing.T) {
		// end_session 只用于节点回收清理（不在 Invoke 动作表）：经
		// CleanupSession 回放 Windows 录制，active:false 即清理完成。
		raw, err := os.ReadFile(filepath.Join("testdata", "windows-0.41.2", "end_session.out.json"))
		if err != nil {
			t.Fatal(err)
		}
		a := newAdapter(t, Config{}, func([]string) ([]byte, error) { return raw, nil })
		if err := a.CleanupSession("l1", "desktop:cua"); err != nil {
			t.Fatalf("err=%v", err)
		}
	})
}
