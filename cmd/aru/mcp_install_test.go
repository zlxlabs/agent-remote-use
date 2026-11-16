package main

// `aru mcp install` 行为验收（M3a）：全部经真实 aruBin + PATH 注入的假
// claude。假 claude 的选项白名单与 `mcp get` 形状来自真实录制（claude
// 2.1.325，testdata/claude-mcp-add-help.txt），遇未声明选项直接失败；
// 每次调用把 argv 逐元素追加进日志文件，调用之间以 "==END==" 分隔行——
// 日志文件不存在即零调用。分隔符不能用 "--"：注册命令本身就带 "--"。TTY 用例用 /dev/ptmx 开真 pty（linux；打不开的环境
// Skip，其余用例不受影响）。XDG_CONFIG_HOME 一律指到全新目录，绝不读写
// 开发机真实 Claude Code / aru 配置。

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// setupMCPInstallEnv 把 XDG_CONFIG_HOME 指到全新目录并返回假 claude 目录
// 与 argv 日志路径。
func setupMCPInstallEnv(t *testing.T) (string, string) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	claudeDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "claude-argv.log")
	return claudeDir, logPath
}

// writeInstallConfig 手写一份最小 config.json + token_file（形状同 up 的
// 写出），供 install 的存在性检查；安装命令本身不解析凭据。
func writeInstallConfig(t *testing.T) (gatewayURL, token string) {
	t.Helper()
	dir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "aru")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	gatewayURL = "https://192.168.10.20:8443"
	token = "install-test-token-not-a-real-secret"
	tokenPath := filepath.Join(dir, "token-file")
	if err := os.WriteFile(tokenPath, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf(`{"gateway":%q,"gateway_pin":"sha256:%064d","token_file":%q}`, gatewayURL, 1, tokenPath)
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	return gatewayURL, token
}

// writeFakeClaude 写假 claude CLI。`mcp add` 只接受录制 help 里出现的
// 选项；`mcp get` 的 not-found 行为按真实录制（exit 1，stderr 带
// No MCP server named）。argv 日志路径由调用方经 ARU_FAKE_CLAUDE_LOG 传入。
func writeFakeClaude(t *testing.T, dir string) {
	t.Helper()
	script := `#!/bin/sh
log="$ARU_FAKE_CLAUDE_LOG"
for a in "$@"; do printf '%s\n' "$a" >> "$log"; done
printf '%s\n' "==END==" >> "$log"
if env | grep -qE '^(ARU_TOKEN|ARU_GATEWAY|ARU_GATEWAY_PIN)=.+'; then
  printf '%s\n' "credential-env" >> "$log"
fi
if [ "$1" = "mcp" ] && [ "$2" = "get" ]; then
  if [ "$ARU_FAKE_CLAUDE_HAS_ARU" = "1" ]; then
    echo "aru  stdio (user config)"
    exit 0
  fi
  echo "No MCP server named \"$3\". Configured servers: none" >&2
  exit 1
fi
if [ "$1" = "mcp" ] && [ "$2" = "add" ]; then
  shift 2
  seen_dd=0
  while [ $# -gt 0 ]; do
    a="$1"
    if [ "$seen_dd" = "0" ]; then
      case "$a" in
        --)
          seen_dd=1
          ;;
        -h|--help)
          ;;
        -e|--env|-H|--header|-s|--scope|-t|--transport|--callback-port|--client-id|--client-secret)
          if [ $# -lt 2 ]; then
            echo "missing value for $a" >&2
            exit 1
          fi
          shift
          ;;
        -*)
          echo "unknown option $a" >&2
          exit 1
          ;;
      esac
    fi
    shift
  done
  if [ "$seen_dd" != "1" ]; then
    echo "missing -- separator" >&2
    exit 1
  fi
  echo "Added stdio MCP server aru"
  exit 0
fi
echo "unsupported invocation" >&2
exit 1
`
	if err := os.WriteFile(filepath.Join(dir, "claude"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func claudePathEnv(claudeDir string) string {
	return "PATH=" + claudeDir + string(os.PathListSeparator) + os.Getenv("PATH")
}

func startMCPInstallCmd(t *testing.T, pathEnv, logPath string, args []string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(aruBin, append([]string{"mcp", "install"}, args...)...)
	cmd.Env = append(os.Environ(), pathEnv, "ARU_FAKE_CLAUDE_LOG="+logPath)
	return cmd
}

// runMCPInstallPipe 以管道 stdin 跑 `aru mcp install`，返回合并输出与退出码。
func runMCPInstallPipe(t *testing.T, pathEnv, logPath, stdin string, args ...string) (string, int) {
	t.Helper()
	cmd := startMCPInstallCmd(t, pathEnv, logPath, args)
	var out bytes.Buffer
	cmd.Stdin = strings.NewReader(stdin)
	cmd.Stdout, cmd.Stderr = &out, &out
	code := 0
	if err := cmd.Run(); err != nil {
		exitErr, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("run aru mcp install: %v", err)
		}
		code = exitErr.ExitCode()
	}
	return out.String(), code
}

// openTestPTY 开一对 pty；ioctl 命令字取 linux 固定值（TIOCGPTN、
// TIOCSPTLCK，与具体架构无关）。打不开一律 Skip：没有 pty 的环境跑不了
// TTY 用例，但不该把它算作功能退化。
func openTestPTY(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skipf("pty fixture is linux-only, GOOS=%s", runtime.GOOS)
	}
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skipf("open /dev/ptmx: %v", err)
	}
	var n int32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), 0x80045430, uintptr(unsafe.Pointer(&n))); errno != 0 {
		master.Close()
		t.Skipf("TIOCGPTN: %v", errno)
	}
	unlock := int32(0)
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), 0x40045431, uintptr(unsafe.Pointer(&unlock))); errno != 0 {
		master.Close()
		t.Skipf("TIOCSPTLCK: %v", errno)
	}
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR, 0)
	if err != nil {
		master.Close()
		t.Skipf("open pty slave: %v", err)
	}
	return master, slave
}

// runMCPInstallTTY 以 pty 作 stdin/stdout 跑 `aru mcp install`，answer 预先
// 写进 pty（行规程会缓冲，aru 读确认时立即可读），返回全部 pty 输出与退出码。
func runMCPInstallTTY(t *testing.T, pathEnv, logPath, answer string, args ...string) (string, int) {
	t.Helper()
	master, slave := openTestPTY(t)
	cmd := startMCPInstallCmd(t, pathEnv, logPath, args)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	if _, err := master.WriteString(answer); err != nil {
		t.Fatalf("write pty: %v", err)
	}
	code := 0
	if err := cmd.Run(); err != nil {
		exitErr, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("run aru mcp install: %v", err)
		}
		code = exitErr.ExitCode()
	}
	// 子进程已退出；关掉父进程手里的 slave 副本，master 才能读到 EIO。
	if err := slave.Close(); err != nil {
		t.Fatalf("close pty slave: %v", err)
	}
	return drainPTY(t, master), code
}

// drainPTY 读干 master 缓冲。ptmx master 上的 SetReadDeadline 不可靠
// （阻塞读不经过 poller），所以用 goroutine 读 + 空闲计时器兑底：2 秒
// 没有新字节即收尾，不依赖 EOF/EIO 的到达时机。
func drainPTY(t *testing.T, master *os.File) string {
	t.Helper()
	chunks := make(chan []byte, 128)
	go func() {
		defer close(chunks)
		tmp := make([]byte, 1024)
		for {
			n, err := master.Read(tmp)
			if n > 0 {
				b := make([]byte, n)
				copy(b, tmp[:n])
				chunks <- b
			}
			if err != nil {
				return
			}
		}
	}()
	var buf bytes.Buffer
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for {
		select {
		case b, ok := <-chunks:
			if !ok {
				return buf.String()
			}
			buf.Write(b)
			if !timer.Stop() {
				<-timer.C
			}
			timer.Reset(2 * time.Second)
		case <-timer.C:
			return buf.String()
		}
	}
}

type claudeLog struct {
	calls   [][]string
	credEnv bool
}

func readClaudeLog(t *testing.T, logPath string) claudeLog {
	t.Helper()
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read claude log %s: %v", logPath, err)
	}
	var out claudeLog
	cur := []string{}
	for _, line := range strings.Split(string(data), "\n") {
		switch {
		case line == "==END==":
			out.calls = append(out.calls, cur)
			cur = []string{}
		case line == "credential-env":
			out.credEnv = true
		case line == "":
		default:
			cur = append(cur, line)
		}
	}
	return out
}

// assertZeroClaudeCalls 用「日志文件不存在」证明假 claude 一次都没被调过。
func assertZeroClaudeCalls(t *testing.T, logPath string) {
	t.Helper()
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Fatalf("claude was invoked; argv log exists at %s", logPath)
	}
}

// assertNoCredentials 断言每次调用的 argv 与环境都不含令牌、网关地址、
// pin 或任何 ARU_* 注入。
func assertNoCredentials(t *testing.T, logPath, gatewayURL, token string) {
	t.Helper()
	log := readClaudeLog(t, logPath)
	if log.credEnv {
		t.Fatalf("claude was invoked with ARU_TOKEN/ARU_GATEWAY/ARU_GATEWAY_PIN in its environment")
	}
	for _, call := range log.calls {
		for _, arg := range call {
			if strings.HasPrefix(arg, "ARU_") || strings.Contains(arg, token) || strings.Contains(arg, gatewayURL) {
				t.Fatalf("credential leaked into claude argv: %q", arg)
			}
		}
	}
}

func TestMCPInstallTTYConfirmRunsClaudeAdd(t *testing.T) {
	claudeDir, logPath := setupMCPInstallEnv(t)
	gatewayURL, token := writeInstallConfig(t)
	writeFakeClaude(t, claudeDir)
	out, code := runMCPInstallTTY(t, claudePathEnv(claudeDir), logPath, "y\n")
	if code != 0 {
		t.Fatalf("exit = %d\n%s", code, out)
	}
	want := "would run: claude mcp add --scope user aru -- " + aruBin + " mcp"
	if !strings.Contains(out, want) {
		t.Fatalf("stdout missing preview %q\n%s", want, out)
	}
	log := readClaudeLog(t, logPath)
	wantCalls := [][]string{
		{"mcp", "get", "aru"},
		{"mcp", "add", "--scope", "user", "aru", "--", aruBin, "mcp"},
	}
	if len(log.calls) != len(wantCalls) {
		t.Fatalf("claude calls = %v, want %v", log.calls, wantCalls)
	}
	for i, call := range wantCalls {
		if !slices.Equal(log.calls[i], call) {
			t.Fatalf("claude argv call %d = %q, want %q", i, log.calls[i], call)
		}
	}
	assertNoCredentials(t, logPath, gatewayURL, token)
	t.Logf("pty transcript:\n%s", out)
}

func TestMCPInstallTTYRefusalRunsNothing(t *testing.T) {
	claudeDir, logPath := setupMCPInstallEnv(t)
	writeInstallConfig(t)
	writeFakeClaude(t, claudeDir)
	out, code := runMCPInstallTTY(t, claudePathEnv(claudeDir), logPath, "n\n")
	if code != 1 {
		t.Fatalf("exit = %d, want 1\n%s", code, out)
	}
	if !strings.Contains(out, "would run: claude mcp add") || !strings.Contains(out, "aborted: nothing executed.") {
		t.Fatalf("missing preview or abort notice\n%s", out)
	}
	assertZeroClaudeCalls(t, logPath)
}

func TestMCPInstallNonInteractiveOnlyPrints(t *testing.T) {
	claudeDir, _ := setupMCPInstallEnv(t)
	writeInstallConfig(t)
	writeFakeClaude(t, claudeDir)
	cases := []struct {
		name    string
		stdin   string
		args    []string
		wantOut string
	}{
		{name: "empty stdin", stdin: "", wantOut: "stdin is not a terminal: nothing executed."},
		{name: "piped y is not a confirmation", stdin: "y\n", wantOut: "stdin is not a terminal: nothing executed."},
		{name: "dry run", stdin: "", args: []string{"--dry-run"}, wantOut: "--dry-run: nothing executed."},
		{name: "scope passthrough", stdin: "", args: []string{"--dry-run", "--scope", "project"},
			wantOut: "would run: claude mcp add --scope project aru -- " + aruBin + " mcp"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logPath := filepath.Join(t.TempDir(), "claude-argv.log")
			out, code := runMCPInstallPipe(t, claudePathEnv(claudeDir), logPath, tc.stdin, tc.args...)
			if code != 0 {
				t.Fatalf("exit = %d\n%s", code, out)
			}
			if !strings.Contains(out, tc.wantOut) {
				t.Fatalf("missing %q\n%s", tc.wantOut, out)
			}
			if !strings.Contains(out, "would run: claude mcp add") {
				t.Fatalf("missing preview\n%s", out)
			}
			assertZeroClaudeCalls(t, logPath)
		})
	}
}

func TestMCPInstallClaudeMissingPrintsManualCommand(t *testing.T) {
	_, logPath := setupMCPInstallEnv(t)
	writeInstallConfig(t)
	out, code := runMCPInstallPipe(t, "PATH="+t.TempDir(), logPath, "")
	if code != 1 {
		t.Fatalf("exit = %d, want 1\n%s", code, out)
	}
	if !strings.Contains(out, "claude CLI not found") || !strings.Contains(out, "claude mcp add --scope user aru --") {
		t.Fatalf("missing reason or manual command\n%s", out)
	}
	assertZeroClaudeCalls(t, logPath)
}

func TestMCPInstallAlreadyRegisteredRefusesAdd(t *testing.T) {
	claudeDir, logPath := setupMCPInstallEnv(t)
	writeInstallConfig(t)
	writeFakeClaude(t, claudeDir)
	t.Setenv("ARU_FAKE_CLAUDE_HAS_ARU", "1")
	out, code := runMCPInstallTTY(t, claudePathEnv(claudeDir), logPath, "y\n")
	if code != 1 {
		t.Fatalf("exit = %d, want 1\n%s", code, out)
	}
	if !strings.Contains(out, "already registered") || !strings.Contains(out, "claude mcp remove aru") {
		t.Fatalf("missing already-registered reason\n%s", out)
	}
	log := readClaudeLog(t, logPath)
	if len(log.calls) != 1 || !slices.Equal(log.calls[0], []string{"mcp", "get", "aru"}) {
		t.Fatalf("claude calls = %v, want only [mcp get aru]", log.calls)
	}
}

func TestMCPInstallMissingConfigFailsFast(t *testing.T) {
	claudeDir, logPath := setupMCPInstallEnv(t)
	writeFakeClaude(t, claudeDir)
	out, code := runMCPInstallPipe(t, claudePathEnv(claudeDir), logPath, "")
	if code != 1 {
		t.Fatalf("exit = %d, want 1\n%s", code, out)
	}
	if !strings.Contains(out, "run `aru up` first") {
		t.Fatalf("missing config reason\n%s", out)
	}
	assertZeroClaudeCalls(t, logPath)
}

func TestMCPInstallRejectsUnknownScope(t *testing.T) {
	out := runExpectFail(t, aruBin, "mcp", "install", "--scope", "global")
	if !strings.Contains(string(out), "--scope must be user, project, or local") {
		t.Fatalf("missing scope validation error\n%s", out)
	}
}

func TestMCPInstallHelpListsFlags(t *testing.T) {
	out := mustHelpOutput(t, "mcp", "install", "--help")
	for _, want := range []string{"usage: aru mcp install", "-scope", "-dry-run", "config.json"} {
		if !strings.Contains(string(out), want) {
			t.Fatalf("missing %q\n%s", want, out)
		}
	}
}

func TestUpHintsMCPInstall(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("ARU_UP_CANDIDATE_IPS", "192.168.10.20")
	out := runCLI(t, aruBin, "up", "--data-dir", t.TempDir())
	if !strings.Contains(string(out), "aru mcp install") {
		t.Fatalf("up output missing aru mcp install hint\n%s", out)
	}
}
