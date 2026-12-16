package exec

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	execdecl "github.com/zlxlabs/agent-remote-use/adapter/exec/decl"
)

func invokeExec(t *testing.T, leaseDir, dispatchID string, params execdecl.Params) (execdecl.Result, error) {
	t.Helper()
	a := New(leaseDir)
	raw, err := json.Marshal(execdecl.Internal{Params: params, LeaseDir: leaseDir, LeaseID: "L", DispatchID: dispatchID})
	if err != nil {
		t.Fatal(err)
	}
	out, err := a.Invoke("exec", raw)
	if err != nil {
		return execdecl.Result{}, err
	}
	var res execdecl.Result
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatal(err, string(out))
	}
	return res, nil
}

// #313：cwd 生效（pwd 输出指定目录）、留空回落租约目录；相对路径、不存在
// 路径与文件路径都 BAD_REQUEST。改坏 run 的 cmd.Dir 接线或 cwd 校验会红。
func TestExecCwd(t *testing.T) {
	leaseDir := t.TempDir()
	cwd := t.TempDir()

	res, err := invokeExec(t, leaseDir, "cwd-explicit", execdecl.Params{Argv: []string{"sh", "-c", "pwd"}, Cwd: cwd})
	if err != nil {
		t.Fatalf("valid cwd rejected: %v", err)
	}
	if got := strings.TrimSpace(res.Stdout); got != cwd {
		t.Fatalf("exec ran in %q, want cwd %q", got, cwd)
	}

	res, err = invokeExec(t, leaseDir, "cwd-default", execdecl.Params{Argv: []string{"sh", "-c", "pwd"}})
	if err != nil {
		t.Fatalf("empty cwd rejected: %v", err)
	}
	if got := strings.TrimSpace(res.Stdout); got != leaseDir {
		t.Fatalf("empty cwd must fall back to lease dir, got %q want %q", got, leaseDir)
	}

	if _, err := invokeExec(t, leaseDir, "cwd-relative", execdecl.Params{Argv: []string{"true"}, Cwd: "relative/dir"}); err == nil || !strings.HasPrefix(err.Error(), "BAD_REQUEST") {
		t.Fatalf("relative cwd must be rejected, got %v", err)
	}
	if _, err := invokeExec(t, leaseDir, "cwd-missing", execdecl.Params{Argv: []string{"true"}, Cwd: filepath.Join(cwd, "missing")}); err == nil || !strings.HasPrefix(err.Error(), "BAD_REQUEST") {
		t.Fatalf("missing cwd must be rejected, got %v", err)
	}
	plain := filepath.Join(leaseDir, "plain.txt")
	if err := os.WriteFile(plain, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := invokeExec(t, leaseDir, "cwd-file", execdecl.Params{Argv: []string{"true"}, Cwd: plain}); err == nil || !strings.HasPrefix(err.Error(), "BAD_REQUEST") {
		t.Fatalf("file cwd must be rejected, got %v", err)
	}
}

// #313：env 叠加到当前进程环境（同名键覆盖），aru-secret 占位符换真值进入
// 子进程；缺真值与非法键 BAD_REQUEST。改坏 env 接线或校验会红。
func TestExecEnvInjectedIntoProcess(t *testing.T) {
	leaseDir := t.TempDir()
	res, err := invokeExec(t, leaseDir, "env", execdecl.Params{
		Argv:    []string{"/bin/sh", "-c", `printf '%s\n' "$ARU_ENH_PLAIN" "$ARU_ENH_SECRET" "$PATH"`},
		Env:     map[string]string{"ARU_ENH_PLAIN": "plain-value", "ARU_ENH_SECRET": "aru-secret:pw", "PATH": "/enhance/bin"},
		Secrets: map[string]string{"pw": "hunter2"},
	})
	if err != nil {
		t.Fatalf("env call rejected: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(res.Stdout), "\n")
	if len(lines) != 3 || lines[0] != "plain-value" || lines[1] != "hunter2" || lines[2] != "/enhance/bin" {
		t.Fatalf("env not injected as expected: %q", res.Stdout)
	}

	if _, err := invokeExec(t, leaseDir, "env-missing-secret", execdecl.Params{Argv: []string{"true"}, Env: map[string]string{"K": "aru-secret:missing"}}); err == nil || !strings.HasPrefix(err.Error(), "BAD_REQUEST") {
		t.Fatalf("missing env secret value must be rejected, got %v", err)
	}
	if _, err := invokeExec(t, leaseDir, "env-invalid", execdecl.Params{Argv: []string{"true"}, Env: map[string]string{"A=B": "v"}}); err == nil || !strings.HasPrefix(err.Error(), "BAD_REQUEST") {
		t.Fatalf("env key containing = must be rejected, got %v", err)
	}
}

// #313：stdin 指向的文件逐字节成为子进程标准输入。改坏 cmd.Stdin 接线会红。
func TestExecStdinFileBytes(t *testing.T) {
	leaseDir := t.TempDir()
	stdinPath := filepath.Join(t.TempDir(), "payload.bin")
	content := "STDIN-PAY-LOAD-42"
	if err := os.WriteFile(stdinPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := invokeExec(t, leaseDir, "stdin", execdecl.Params{Argv: []string{"cat"}, Stdin: stdinPath})
	if err != nil {
		t.Fatalf("stdin call rejected: %v", err)
	}
	if res.Stdout != content || res.StdoutBytes != int64(len(content)) {
		t.Fatalf("stdin bytes mismatch: stdout=%q bytes=%d want %q (%d)", res.Stdout, res.StdoutBytes, content, len(content))
	}
}
