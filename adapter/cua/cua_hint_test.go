package cua

import (
	"strings"
	"testing"
)

// 拒绝类错误消息附修正提示：未声明参数的消息含参数名、动作名与
// device_tools 指引，不回显参数值。改坏 validateParams 的白名单分支会红。
func TestUndeclaredParamHint(t *testing.T) {
	a := newAdapter(t, Config{}, nil)
	_, err := a.BuildCall("click", withSession("aru-l1", map[string]any{"bogus": "secret-value"}))
	if err == nil {
		t.Fatal("bogus parameter accepted")
	}
	msg := err.Error()
	for _, want := range []string{"bogus", "is not declared for action click", "device_tools"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("hint missing %q: %s", want, msg)
		}
	}
	if strings.Contains(msg, "secret-value") {
		t.Fatalf("hint leaks the parameter value: %s", msg)
	}
}

// Agent 传 session 键在绑定阶段被拒，消息说明由节点按租约填写并指向
// device_tools。改坏 BindSession 的 session 拒绝分支会红。
func TestBindSessionHint(t *testing.T) {
	_, err := BindSession([]byte(`{"session":"secret-value"}`), "l_1")
	if err == nil {
		t.Fatal("session key accepted")
	}
	msg := err.Error()
	for _, want := range []string{"session", "is filled by the node with the lease id", "device_tools"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("hint missing %q: %s", want, msg)
		}
	}
	if strings.Contains(msg, "secret-value") {
		t.Fatalf("hint leaks the parameter value: %s", msg)
	}
}
