package desktop

import (
	"strings"
	"testing"
)

// 拒绝类错误消息附修正提示：参数名、原因（由节点填写 / 能写任意路径 /
// 能包住任意动作）与 device_tools 指引，且不回显参数值（工具参数不进
// 消息）。改坏 buildArgv 的 forbiddenParam 分支、白名单分支或
// BindSession 的 session 拒绝，任一断言会红。
func TestForbiddenParamHints(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		k      string
		reason string
	}{
		{"session", "is filled by the node with the lease id"},
		{"--session", "is filled by the node with the lease id"},
		{"_aru_session", "is filled by the node with the lease id"},
		{"--trace", "can write an arbitrary path and is not exposed"},
		{"--debug", "can write an arbitrary path and is not exposed"},
		{"--screenshot", "can write an arbitrary path and is not exposed"},
		{"path", "can write an arbitrary path and is not exposed"},
		{"--batch", "can wrap arbitrary actions and is not exposed"},
	} {
		params := `{"` + tc.k + `":"secret-value"}`
		_, err := buildArgv("windows", "snapshot", []byte(params), "sess", dir)
		if err == nil {
			t.Fatalf("%s accepted", tc.k)
		}
		msg := err.Error()
		for _, want := range []string{tc.k, tc.reason, "device_tools"} {
			if !strings.Contains(msg, want) {
				t.Fatalf("%s hint missing %q: %s", tc.k, want, msg)
			}
		}
		if strings.Contains(msg, "secret-value") {
			t.Fatalf("%s hint leaks the parameter value: %s", tc.k, msg)
		}
	}
}

func TestUndeclaredParamHint(t *testing.T) {
	_, err := buildArgv("windows", "snapshot", []byte(`{"bogus":"secret-value"}`), "sess", t.TempDir())
	if err == nil {
		t.Fatal("bogus parameter accepted")
	}
	msg := err.Error()
	for _, want := range []string{"bogus", "is not declared for action snapshot", "device_tools"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("hint missing %q: %s", want, msg)
		}
	}
	if strings.Contains(msg, "secret-value") {
		t.Fatalf("hint leaks the parameter value: %s", msg)
	}
}

func TestBatchNotDeclaredHint(t *testing.T) {
	_, err := buildArgv("windows", "batch", []byte(`{}`), "sess", t.TempDir())
	if err == nil {
		t.Fatal("batch accepted")
	}
	for _, want := range []string{"batch is not declared", "wrap arbitrary actions", "device_tools"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("hint missing %q: %s", want, err.Error())
		}
	}
}

// Agent 传 --session 在节点绑定阶段就被拒（BindSession），消息说明由节点
// 按租约填写并指向 device_tools，不回显传入的值。
func TestBindSessionHint(t *testing.T) {
	for _, k := range []string{"session", "--session", "_aru_session"} {
		params := `{"` + k + `":"secret-value"}`
		_, err := BindSession([]byte(params), "l_1")
		if err == nil {
			t.Fatalf("%s accepted", k)
		}
		msg := err.Error()
		for _, want := range []string{k, "is filled by the node with the lease id", "device_tools"} {
			if !strings.Contains(msg, want) {
				t.Fatalf("%s hint missing %q: %s", k, want, msg)
			}
		}
		if strings.Contains(msg, "secret-value") {
			t.Fatalf("%s hint leaks the parameter value: %s", k, msg)
		}
	}
}
