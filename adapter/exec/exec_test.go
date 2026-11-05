package exec

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	execdecl "github.com/zlxlabs/agent-remote-use/adapter/exec/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func testParams(dir string, argv ...string) []byte {
	b, _ := json.Marshal(execdecl.Internal{
		Params: execdecl.Params{Argv: argv}, LeaseDir: dir, LeaseID: "L1", DispatchID: "d_1",
	})
	return b
}

type invokeResult struct {
	ExitCode int    `json:"exit_code"`
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	Timeout  bool   `json:"timeout"`
	Canceled bool   `json:"canceled"`
}

// 改坏 adapter/exec/exec.go 的 argv 传递（如拼成单串走 shell）或工作目录
// 设置会红：断言真实子进程按数组收到参数、cwd 是租约目录。
func TestInvokeRunsArgvInLeaseDir(t *testing.T) {
	dir := t.TempDir()
	a := New(dir)
	// argv[0] 经 PATH 查找、其余原样传递；pwd 断言工作目录、"$@" 断言数组原样。
	out, err := a.Invoke("exec", testParams(dir, "sh", "-c", `printf '%s|%s' "$1" "$2"; echo; pwd`, "sh", "arg one", "arg/two"))
	if err != nil {
		t.Fatal(err, string(out))
	}
	var res invokeResult
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatal(err, string(out))
	}
	if res.ExitCode != 0 {
		t.Fatalf("exit_code=%d stderr=%s", res.ExitCode, res.Stderr)
	}
	wd, _ := os.Getwd()
	abs, err := filepath.Abs(dir)
	if err != nil {
		t.Fatal(err)
	}
	if wd == abs {
		t.Fatal("sanity: test cwd equals lease dir")
	}
	if !strings.HasSuffix(strings.TrimSpace(res.Stdout), filepath.Base(abs)) {
		t.Fatalf("cwd not lease dir: %q (want suffix %q)", res.Stdout, filepath.Base(abs))
	}
	if !strings.HasPrefix(strings.TrimSpace(res.Stdout), "arg one|arg/two") {
		t.Fatalf("argv not passed as array: %q", res.Stdout)
	}
}

// 改坏 adapter/exec/exec.go 的溢出切分（如全量内联或不落溢出文件）会红：
// stdout 超 1 MiB 时前 1 MiB 内联、超出部分写溢出文件且路径在租约目录下。
func TestInvokeStdoutOverflowGoesToFile(t *testing.T) {
	dir := t.TempDir()
	a := New(dir)
	out, err := a.Invoke("exec", testParams(dir, "sh", "-c", "head -c 1049088 /dev/zero | tr '\\0' A"))
	if err != nil {
		t.Fatal(err)
	}
	var res execdecl.Result
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatal(err)
	}
	if res.StdoutBytes != 1049088 {
		t.Fatalf("stdout_bytes=%d want 1049088", res.StdoutBytes)
	}
	if len(res.Stdout) != execdecl.StreamCap {
		t.Fatalf("inline stdout len=%d want %d", len(res.Stdout), execdecl.StreamCap)
	}
	if res.StdoutOverflow == "" {
		t.Fatal("overflow path missing")
	}
	if !strings.HasPrefix(res.StdoutOverflow, dir) {
		t.Fatalf("overflow outside lease dir: %s", res.StdoutOverflow)
	}
	b, err := os.ReadFile(res.StdoutOverflow)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(b)) != 1049088-execdecl.StreamCap {
		t.Fatalf("overflow file len=%d want %d", len(b), 1049088-execdecl.StreamCap)
	}
}

// 改坏超时终止（如不终止进程树直接返回）会红：短超时的 sleep 被杀，
// 结果标 timeout 且调用及时返回。
func TestInvokeTimeoutKillsProcessTree(t *testing.T) {
	dir := t.TempDir()
	a := New(dir)
	b, _ := json.Marshal(execdecl.Internal{
		Params:   execdecl.Params{Argv: []string{"sh", "-c", "sleep 30 & sleep 30"}, TimeoutSeconds: 2}, // 子进程 + 孙进程
		LeaseDir: dir, LeaseID: "L1", DispatchID: "d_t1",
	})
	start := time.Now()
	out, err := a.Invoke("exec", b)
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 15*time.Second {
		t.Fatalf("timeout kill took too long: %v", elapsed)
	}
	var res invokeResult
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatal(err, string(out))
	}
	if !res.Timeout {
		t.Fatalf("timeout flag not set: %s", out)
	}
}

// 改坏 CancelCall（如取消不终止进程）会红：cancel 后 sleep 被杀且结果标 canceled。
func TestCancelCallTerminates(t *testing.T) {
	dir := t.TempDir()
	a := New(dir)
	params, _ := json.Marshal(execdecl.Internal{
		Params: execdecl.Params{Argv: []string{"sh", "-c", "sleep 30"}}, LeaseDir: dir, LeaseID: "L1", DispatchID: "d_c1",
	})
	done := make(chan []byte, 1)
	errCh := make(chan error, 1)
	go func() {
		out, err := a.Invoke("exec", params)
		done <- out
		errCh <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		a.mu.Lock()
		_, running := a.running["d_c1"]
		a.mu.Unlock()
		if running {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !a.CancelCall("d_c1") {
		t.Fatal("CancelCall returned false for a running call")
	}
	select {
	case out := <-done:
		var res invokeResult
		if err := json.Unmarshal(out, &res); err != nil {
			t.Fatal(err, string(out))
		}
		if !res.Canceled {
			t.Fatalf("canceled flag not set: %s", out)
		}
		if err := <-errCh; err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("invoke did not return after cancel")
	}
	if a.CancelCall("d_c1") {
		t.Fatal("CancelCall should return false after the call finished")
	}
}

// 改坏 CleanupSession（如按 dispatchID 匹配租约）会红：租约名下全部进程被终止。
func TestCleanupSessionKillsLeaseProcs(t *testing.T) {
	dir := t.TempDir()
	a := New(dir)
	params1, _ := json.Marshal(execdecl.Internal{
		Params: execdecl.Params{Argv: []string{"sh", "-c", "sleep 30"}}, LeaseDir: dir, LeaseID: "L1", DispatchID: "d_k1",
	})
	params2, _ := json.Marshal(execdecl.Internal{
		Params: execdecl.Params{Argv: []string{"sh", "-c", "sleep 30"}}, LeaseDir: dir, LeaseID: "L2", DispatchID: "d_k2",
	})
	errs := make(chan error, 2)
	go func() { _, err := a.Invoke("exec", params1); errs <- err }()
	go func() { _, err := a.Invoke("exec", params2); errs <- err }()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		a.mu.Lock()
		n := len(a.running)
		a.mu.Unlock()
		if n == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := a.CleanupSession("L1", "exec"); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-errs:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("L1 invoke did not return after cleanup")
	}
	a.mu.Lock()
	_, still := a.running["d_k2"]
	a.mu.Unlock()
	if !still {
		t.Fatal("L2 process should not be affected by L1 cleanup")
	}
	if err := a.CleanupSession("L2", "exec"); err != nil {
		t.Fatal(err)
	}
	if err := <-errs; err != nil {
		t.Fatal(err)
	}
}

// 改坏 secret 占位符解析（如漏替换）会红：占位符被换成真值进 argv。
func TestInvokeReplacesSecretRef(t *testing.T) {
	dir := t.TempDir()
	a := New(dir)
	b, _ := json.Marshal(execdecl.Internal{
		Params: execdecl.Params{
			Argv:    []string{"sh", "-c", `printf '%s' "$1"`, "sh", "aru-secret:pw"},
			Secrets: map[string]string{"pw": "s3cret-value"},
		},
		LeaseDir: dir, LeaseID: "L1", DispatchID: "d_s1",
	})
	out, err := a.Invoke("exec", b)
	if err != nil {
		t.Fatal(err, string(out))
	}
	var res invokeResult
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatal(err)
	}
	if res.Stdout != "s3cret-value" {
		t.Fatalf("secret not substituted: %q", res.Stdout)
	}
}

// 改坏参数校验（如放过空占位真值）会红。
func TestInvokeRejectsBadParams(t *testing.T) {
	dir := t.TempDir()
	a := New(dir)
	cases := []struct {
		name   string
		params string
	}{
		{"empty argv", `{"argv":[],"_lease_dir":"x","_lease_id":"L","_dispatch_id":"d"}`},
		{"no lease dir", `{"argv":["true"]}`},
		{"missing secret", `{"argv":["aru-secret:pw"],"secrets":{},"_lease_dir":"x","_lease_id":"L","_dispatch_id":"d"}`},
		{"timeout over limit", `{"argv":["true"],"timeout_seconds":1801,"_lease_dir":"x","_lease_id":"L","_dispatch_id":"d"}`},
	}
	for _, tc := range cases {
		_, err := a.Invoke("exec", []byte(tc.params))
		if err == nil || !proto.Is(err, proto.BAD_REQUEST) {
			t.Fatalf("%s: want BAD_REQUEST, got %v", tc.name, err)
		}
	}
	if _, err := a.Invoke("nope", testParams(dir, "true")); err == nil {
		t.Fatal("unknown tool should be rejected")
	}
}

// 改坏 lease.json 写入（如字段名与回收协议不一致）会红。
func TestLeaseProcFileWrittenOnLinux(t *testing.T) {
	dir := t.TempDir()
	a := New(dir)
	out, err := a.Invoke("exec", testParams(dir, "true"))
	if err != nil {
		t.Fatal(err, string(out))
	}
	b, err := os.ReadFile(filepath.Join(dir, "leases", "L1", "lease.json"))
	if err != nil {
		t.Fatal(err)
	}
	var lp struct {
		PID       int    `json:"pid"`
		StartTime string `json:"start_time"`
	}
	if err := json.Unmarshal(b, &lp); err != nil {
		t.Fatal(err, string(b))
	}
	if lp.PID <= 0 {
		t.Fatalf("lease.json pid=%d", lp.PID)
	}
}

// security-reclaim-quarantine-oversize-stdio：进程树终止后 stdio 复制必须
// 结束，回收等待窗口内调用必须返回；残留孙进程（脱离进程组、持有管道
// 写端）不得让 cmd.Wait 卡住。改坏 run 的管道生命周期会红。
func TestReclaimTerminateReturnsDespiteResidualGrandchild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("setsid harness is unix-only")
	}
	dir := t.TempDir()
	a := New(dir)
	type outcome struct {
		out []byte
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				done <- outcome{err: fmt.Errorf("invoke panicked: %v", r)}
			}
		}()
		out, err := a.Invoke("exec", testParams(dir, "sh", "-c", "setsid sleep 100 & wait"))
		done <- outcome{out: out, err: err}
	}()
	// 等进程登记（Invoke 启动进程后注册 running）。
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		a.mu.Lock()
		registered := len(a.running)
		a.mu.Unlock()
		if registered == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	a.mu.Lock()
	registered := len(a.running)
	a.mu.Unlock()
	if registered != 1 {
		t.Fatal("exec process never registered")
	}

	// 回收：终止进程树（孙进程 setsid 脱离组存活、持有 stdout 写端）。
	start := time.Now()
	if err := a.CleanupSession("L1", "exec"); err != nil {
		t.Fatal(err)
	}
	var res outcome
	select {
	case res = <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("invoke did not return within the reclaim wait window")
	}
	// SIGKILL 后进程即死，调用只差管道收尾：必须在秒级窗口内返回，
	// 不能卡住回收（旧实现等 stdio EOF 到 10 秒兜底）。
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("invoke returned too late after reclaim: %v", elapsed)
	}
	if res.err != nil {
		t.Fatalf("reclaim must not panic or error with a residual grandchild: %v", res.err)
	}
	var r execdecl.Result
	if err := json.Unmarshal(res.out, &r); err != nil {
		t.Fatal(err, string(res.out))
	}
	// 现场还原：显式终止残留孙进程（setsid 脱离了进程组，回收杀不到它）。
	if err := exec.Command("pkill", "-f", "sleep 100").Run(); err != nil {
		t.Logf("pkill residual grandchild: %v", err)
	}
	pollDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(pollDeadline) {
		if err := exec.Command("pgrep", "-f", "sleep 100").Run(); err != nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("residual grandchild outlived the test window")
}
