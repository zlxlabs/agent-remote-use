package exec

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	execdecl "github.com/zlxlabs/agent-remote-use/adapter/exec/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestDeclaredInputSchemaMatchesParams(t *testing.T) {
	schema := execdecl.Declaration.Actions[0].InputSchema
	properties, ok := schema["properties"].(map[string]any)
	if !ok || schema["type"] != "object" || schema["additionalProperties"] != false || len(properties) != reflect.TypeOf(execdecl.Params{}).NumField() {
		t.Fatalf("exec input schema=%v", schema)
	}
	var required []string
	paramsType := reflect.TypeOf(execdecl.Params{})
	for i := 0; i < paramsType.NumField(); i++ {
		field := paramsType.Field(i)
		name, options, _ := strings.Cut(field.Tag.Get("json"), ",")
		property, exists := properties[name].(map[string]any)
		if !exists {
			t.Errorf("Params.%s missing schema property %q", field.Name, name)
			continue
		}
		want := map[reflect.Kind]string{reflect.Slice: "array", reflect.Int64: "integer", reflect.Map: "object", reflect.String: "string"}[field.Type.Kind()]
		if property["type"] != want {
			t.Errorf("%s schema=%v want type=%s", name, property, want)
		}
		if field.Type.Kind() == reflect.Slice {
			items, ok := property["items"].(map[string]any)
			if !ok || items["type"] != "string" {
				t.Errorf("%s items=%v want string", name, property["items"])
			}
		}
		if field.Type.Kind() == reflect.Map {
			values, ok := property["additionalProperties"].(map[string]any)
			if !ok || values["type"] != "string" {
				t.Errorf("%s values must be strings: %v", name, property)
			}
		}
		if options == "" {
			required = append(required, name)
		}
	}
	if !reflect.DeepEqual(schema["required"], required) {
		t.Fatalf("required=%v want=%v", schema["required"], required)
	}
}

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
	marker := filepath.Join(dir, "started")
	b, _ := json.Marshal(execdecl.Internal{
		Params:   execdecl.Params{Argv: []string{"sh", "-c", `: > "$1"; sleep 30 & sleep 30`, "sh", marker}, TimeoutSeconds: 1}, // 子进程 + 孙进程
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
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("subprocess did not start before timeout: %v", err)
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

func TestInvokeTimeoutSecondsBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name     string
		seconds  string
		rejected bool
	}{
		{"over", "1801", true},
		{"overflow_negative", "9223372037", true},
		{"overflow_short", "18446744074", true},
		{"max_int64", "9223372036854775807", true},
		{"limit", "1800", false},
		{"missing", "", false},
		{"zero", "0", false},
		{"negative", "-1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			marker := filepath.Join(dir, "started")
			params := map[string]any{"argv": []string{"sh", "-c", `touch "$1"`, "sh", marker}}
			if tc.seconds != "" {
				params["timeout_seconds"] = json.Number(tc.seconds)
			}
			payload, err := json.Marshal(map[string]any{"params": params, "lease_dir": dir, "lease_id": "L1", "dispatch_id": "d_1"})
			if err != nil {
				t.Fatal(err)
			}
			out, err := New(dir).Invoke("exec", payload)
			_, statErr := os.Stat(marker)
			if tc.rejected {
				if !proto.Is(err, proto.BAD_REQUEST) || err.Error() != "BAD_REQUEST: exec timeout exceeds the 30 minute limit" {
					t.Errorf("error=%v output=%s; want timeout BAD_REQUEST", err, out)
				}
				if !os.IsNotExist(statErr) {
					t.Errorf("process marker stat error=%v, want absent", statErr)
				}
			} else if err != nil || statErr != nil {
				t.Errorf("error=%v output=%s marker error=%v; want successful process", err, out, statErr)
			}
		})
	}
}

// 已证明退出的短命调用不得留记录给下一次回收（PID 可能已经复用）。
func TestLeaseProcFileRemovedAfterExitOnLinux(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("process identity is Linux-only")
	}
	dir := t.TempDir()
	a := New(dir)
	out, err := a.Invoke("exec", testParams(dir, "true"))
	if err != nil {
		t.Fatal(err, string(out))
	}
	if _, err := os.Stat(filepath.Join(dir, "leases", "L1", "procs", "d_1.json")); !os.IsNotExist(err) {
		t.Fatalf("completed exec process record still present: %v", err)
	}
}

func TestDarwinExecKeepsIntentForLiveGroup(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("checks macOS fail-closed process intent")
	}
	dir := t.TempDir()
	gate := filepath.Join(dir, "exit-gate")
	if err := exec.Command("mkfifo", gate).Run(); err != nil {
		t.Fatal(err)
	}
	fifo, err := os.OpenFile(gate, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer fifo.Close()
	defer fifo.WriteString("release\n") // 放行仍持有组身份的后台进程。
	out, err := New(dir).Invoke("exec", testParams(dir, "sh", "-c",
		`(IFS= read -r line < "$1") >/dev/null 2>&1 & echo done`, "sh", gate))
	if err != nil {
		t.Fatalf("exec failed: %v", err)
	}
	var result execdecl.Result
	if err := json.Unmarshal(out, &result); err != nil || result.ExitCode != 0 || result.Stdout != "done\n" {
		t.Fatalf("exec result %s: %v", out, err)
	}
	path := filepath.Join(dir, "leases", "L1", "procs", "d_1.json")
	if b, err := os.ReadFile(path); err != nil || len(b) != 0 {
		t.Fatalf("live group must leave an unresolved start intent for reclaim: bytes=%q err=%v", b, err)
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

// security-reclaim-quarantine-oversize-stdio 回归（P1）：cmd.Wait 返回后
// 必须等复制 goroutine 读到 EOF（宽限期 stdioGrace）再收管道——立即关读端
// 会把还在管道里的 stdout 静默丢掉（结果错但不报错）。
// 短命令循环 ≥200 次，每次断言 stdout 逐字节完整。
// 改坏 run 的 stdio 等待（Wait 返回后立即关读端）会红。
func TestInvokeStdoutCompleteAcrossRepeatedInvocations(t *testing.T) {
	dir := t.TempDir()
	a := New(dir)
	for i := 0; i < 200; i++ {
		want := fmt.Sprintf("hello-%04d", i)
		params, err := json.Marshal(execdecl.Internal{
			Params: execdecl.Params{Argv: []string{"printf", want}}, LeaseDir: dir,
			LeaseID: "L1", DispatchID: fmt.Sprintf("d_repeat_%d", i),
		})
		if err != nil {
			t.Fatal(err)
		}
		out, err := a.Invoke("exec", params)
		if err != nil {
			t.Fatalf("iteration %d: %v", i, err)
		}
		var res execdecl.Result
		if err := json.Unmarshal(out, &res); err != nil {
			t.Fatalf("iteration %d: %v (%s)", i, err, out)
		}
		if res.Stdout != want {
			t.Fatalf("iteration %d stdout truncated: got %q want %q", i, res.Stdout, want)
		}
	}
}

// 正常退出但有后台孙进程持 stdout：子进程先退出，孙进程在之后写出尾部
// 内容并持写端到退出。调用必须在宽限期加余量内返回，且孙进程写的内容
// 已捕获。改坏 run 的 stdio 等待（立即关读端）会红（尾部内容必丢）。
func TestInvokeCapturesOutputAfterChildExitFromHoldingGrandchild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("setsid and mkfifo harness is unix-only")
	}
	dir := t.TempDir()
	gate := filepath.Join(dir, "gate")
	gcReady := filepath.Join(dir, "gc-ready")
	leaderDone := filepath.Join(dir, "leader-done")
	for _, p := range []string{gate, gcReady, leaderDone} {
		if out, err := exec.Command("mkfifo", p).CombinedOutput(); err != nil {
			t.Fatalf("mkfifo %s: %v (%s)", p, out, err)
		}
	}
	type invokeOutcome struct {
		out []byte
		err error
	}
	done := make(chan invokeOutcome, 1)
	a := New(dir)
	const script = `echo early
setsid sh -c '
  printf "ready\n" > "$2"
  read -r _ < "$1"
  echo late-from-grandchild
' sh "$1" "$2" &
read -r _ < "$2"
exec 3>"$3"
printf '%s\n' "$$" >&3
exec 3>&-
exit 0`
	start := time.Now()
	go func() {
		out, err := a.Invoke("exec", testParams(dir, "sh", "-c", script, "sh", gate, gcReady, leaderDone))
		done <- invokeOutcome{out: out, err: err}
	}()
	leaderCh := make(chan int, 1)
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		f, err := os.OpenFile(leaderDone, os.O_RDONLY, 0)
		if err != nil {
			leaderCh <- -1
			return
		}
		var buf [64]byte
		var raw strings.Builder
		for {
			n, rerr := f.Read(buf[:])
			if n > 0 {
				raw.Write(buf[:n])
			}
			if rerr != nil {
				break
			}
		}
		_ = f.Close()
		pid, perr := strconv.Atoi(strings.TrimSpace(raw.String()))
		if perr != nil {
			leaderCh <- -1
			return
		}
		leaderCh <- pid
	}()
	released := false
	t.Cleanup(func() {
		if !released {
			if f, err := os.OpenFile(gate, os.O_WRONLY, 0); err == nil {
				_ = f.Close()
			}
		}
		select {
		case <-readerDone:
		default:
			if f, err := os.OpenFile(leaderDone, os.O_WRONLY, 0); err == nil {
				_ = f.Close()
			}
			<-readerDone
		}
	})
	var leaderPID int
	select {
	case leaderPID = <-leaderCh:
		if leaderPID <= 0 {
			t.Fatal("failed to receive leader exit handshake")
		}
	case got := <-done:
		t.Fatalf("invoke returned before leader exit handshake: err=%v out=%s", got.err, got.out)
	case <-time.After(5 * time.Second):
		t.Fatal("leader did not complete exit handshake")
	}
	if runtime.GOOS == "linux" {
		statPath := filepath.Join("/proc", strconv.Itoa(leaderPID), "stat")
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			b, err := os.ReadFile(statPath)
			if os.IsNotExist(err) {
				break
			}
			if err == nil {
				if i := strings.LastIndexByte(string(b), ')'); i >= 0 {
					fields := strings.Fields(string(b[i+1:]))
					if len(fields) > 0 && fields[0] == "Z" {
						break
					}
				}
			}
			runtime.Gosched()
		}
	}
	gf, err := os.OpenFile(gate, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, werr := gf.WriteString("go\n")
	cerr := gf.Close()
	released = true
	if werr != nil || cerr != nil {
		t.Fatalf("release grandchild gate: write=%v close=%v", werr, cerr)
	}
	got := <-done
	if got.err != nil {
		t.Fatal(got.err)
	}
	elapsed := time.Since(start)
	var res execdecl.Result
	if err := json.Unmarshal(got.out, &res); err != nil {
		t.Fatal(err, string(got.out))
	}
	if !strings.Contains(res.Stdout, "early") || !strings.Contains(res.Stdout, "late-from-grandchild") {
		t.Fatalf("grandchild output must be captured even though it is written after the child exits, got %q", res.Stdout)
	}
	if elapsed > stdioGrace+2*time.Second {
		t.Fatalf("invoke must return within the grace window plus margin, took %v", elapsed)
	}
}
