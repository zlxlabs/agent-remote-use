package webbridge

import (
	"strings"
	"testing"
)

// 拒绝类错误消息附修正提示：未声明动作的消息含动作名、原因与 device_tools
// 指引。改坏 Invoke 的 declaredAction 检查会红。
func TestUndeclaredActionHint(t *testing.T) {
	adapter, err := New(Config{DataDir: t.TempDir(), Profile: Profile{Name: "work", Command: "not-started", Args: []string{"--addr", "127.0.0.1:{port}"}}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = adapter.Invoke("attach_tab", []byte(`{}`))
	if err == nil {
		t.Fatal("undeclared action accepted")
	}
	for _, want := range []string{"attach_tab", "WebBridge action is not declared", "device_tools"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("hint missing %q: %s", want, err.Error())
		}
	}
}

// Agent 传 session 字段在绑定阶段被拒，消息说明由节点按租约与 profile
// 填写并指向 device_tools。改坏 BindSession 的 session 拒绝分支会红。
func TestBindSessionHint(t *testing.T) {
	_, err := BindSession([]byte(`{"session":"secret-value"}`), "l_1", "work")
	if err == nil {
		t.Fatal("session field accepted")
	}
	for _, want := range []string{"session", "is filled by the node with the lease and profile", "device_tools"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("hint missing %q: %s", want, err.Error())
		}
	}
}
