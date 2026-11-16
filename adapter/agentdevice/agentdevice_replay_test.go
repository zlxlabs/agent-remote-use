package agentdevice

// 成功路径回放：每个动作的 argv 必须命中 testdata/0.21.37 的录制形状
// （假 CLI 做逐元素形状校验，未录制的 argv 形状直接失败），成功结果按
// 原样字节返回（仅做录制 session 名 → 本租约 session 名的占位替换，
// 与假 CLI 共用 applyReplay，避免期望值与回放行为漂移）。
// 改坏 buildCall 的动作位置参数组装（如丢 --settle、-i、--in-app、改
// scroll/wait 的数值格式）会让假 CLI 以 rc=92 拒绝、本表对应用例红。

import (
	"bytes"
	"testing"

	"github.com/zlxlabs/agent-remote-use/adapter/agentdevice/agentdevicefake"
)

func TestInvokeReplaysRecordings(t *testing.T) {
	cases := []struct {
		name   string
		dir    string
		rec    string // 录制里的 session 名
		tool   string
		params map[string]any
	}{
		{"open", "38-open-probe2", "aru-probe-2", "open", map[string]any{"bundle_id": "com.apple.MobileAddressBook"}},
		{"snapshot", "03-snapshot-i-blank", "aru-probe-1", "snapshot", nil},
		{"get text", "05-get-text", "aru-probe-1", "get", map[string]any{"ref": "@e12"}},
		{"is selector", "06b-is-visible-selector", "aru-probe-1", "is", map[string]any{"selector": `label="添加"`}},
		{"press settle", "07-press-add-settle", "aru-probe-1", "press", map[string]any{"ref": "@e4"}},
		{"fill", "09-fill-firstname", "aru-probe-1", "fill", map[string]any{"ref": "@e13", "text": "Aru Probe"}},
		{"type", "10-type-append", "aru-probe-1", "type", map[string]any{"text": " Contract"}},
		{"scroll", "11-scroll-down", "aru-probe-1", "scroll", map[string]any{"direction": "down", "amount": 0.4}},
		{"wait", "12-wait-1500", "aru-probe-1", "wait", map[string]any{"ms": 1500}},
		{"back in-app", "30-back-in-app", "aru-probe-1", "back", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			step := fakeStep{Dir: c.dir, Map: map[string]string{c.rec: leaseSess}}
			a := startFake(t, []fakeStep{step})
			out, err := a.Invoke(c.tool, bindParams(t, a, c.params))
			if err != nil {
				t.Fatalf("Invoke(%s): %v", c.tool, err)
			}
			want := agentdevicefake.Replay(recordingBytes(t, c.dir, "stdout"), step, nil)
			if !bytes.Equal(out, want) {
				t.Fatalf("out bytes differ from replayed recording:\n got %s\nwant %s", out, want)
			}
		})
	}
}
