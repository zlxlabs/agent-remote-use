// aru mcp install（M3a，design.md 要点 10/11）：经 Claude Code 官方 CLI
// （claude mcp add）把本 aru 注册为 MCP 服务器，不手写 Claude Code 的
// 配置文件。注册项是 `<aru 绝对路径> mcp`，不含令牌、网关地址、pin，
// 也不注入任何 ARU_* 环境变量——凭据由 `aru mcp` 运行时经
// client.resolveConn 从 config.json 解析（M1c-1）。交互规则：先打印将
// 运行的完整 argv；TTY 下 [y/N] 确认后才执行，非 TTY 或 --dry-run 只
// 打印不执行；已存在同名注册不覆盖；管道喂入的 y 不构成确认。
package main

import (
	"bufio"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"

	"github.com/zlxlabs/agent-remote-use/client"
)

func runMCPInstall(args []string) int {
	return runMCPInstallFor(args, runtime.GOOS)
}

func runMCPInstallFor(args []string, goos string) int {
	fs := flag.NewFlagSet("mcp install", flag.ContinueOnError)
	scope := fs.String("scope", "user", "Claude Code configuration scope (user, project, or local)")
	dryRun := fs.Bool("dry-run", false, "print the command that would run, then exit without registering")
	if code := parseOrHelp(fs, "mcp install", "Register aru as an MCP server in Claude Code via the official claude CLI; credentials are resolved from config.json by 'aru mcp' at serve time.", args); code >= 0 {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(os.Stderr, "mcp install takes no positional arguments")
		return 2
	}
	switch *scope {
	case "user", "project", "local":
	default:
		fmt.Fprintln(os.Stderr, "--scope must be user, project, or local")
		return 2
	}
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	configPath, err := client.ConfigFilePathFor(goos, os.Getenv, os.UserHomeDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	if _, err := os.Stat(configPath); err != nil {
		if os.IsNotExist(err) {
			if goos == "windows" {
				fmt.Fprintf(os.Stderr, "no aru config at %s; see https://github.com/zlxlabs/agent-remote-use/blob/main/docs/deploy.md#independent-client-configuration-and-tls-pin\n", configPath)
			} else {
				fmt.Fprintf(os.Stderr, "no aru config at %s; run `aru up` first or see https://github.com/zlxlabs/agent-remote-use/blob/main/docs/deploy.md#independent-client-configuration-and-tls-pin\n", configPath)
			}
			return 1
		}
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	claude, err := exec.LookPath("claude")
	if err != nil {
		fmt.Fprintf(os.Stderr, "claude CLI not found in PATH; install Claude Code, or register manually with:\n  %s\n", mcpInstallCommand(*scope, exe))
		return 1
	}
	// 预览在一切 claude 子进程调用之前：非 TTY 与 --dry-run 路径零调用。
	cmdline := mcpInstallCommand(*scope, exe)
	fmt.Fprintf(os.Stdout, "would run: %s\n", cmdline)
	if *dryRun {
		fmt.Fprintln(os.Stdout, "--dry-run: nothing executed.")
		return 0
	}
	if !stdinIsTerminal() {
		fmt.Fprintln(os.Stdout, "stdin is not a terminal: nothing executed.")
		return 0
	}
	fmt.Fprintf(os.Stdout, "proceed? [y/N] ")
	answer, readErr := bufio.NewReader(os.Stdin).ReadString('\n')
	reply := strings.ToLower(strings.TrimSpace(answer))
	if readErr != nil || (reply != "y" && reply != "yes") {
		fmt.Fprintln(os.Stderr, "aborted: nothing executed.")
		return 1
	}
	// 确认之后才做同名检测与注册。claude mcp get 的形状是真实录制
	// （claude 2.1.325）：不存在时 exit 1，存在时 exit 0；非 0 一律视为
	// 未注册，真冲突由 claude mcp add 自己 fail loud，不自动覆盖。
	if err := exec.Command(claude, "mcp", "get", "aru").Run(); err == nil {
		fmt.Fprintln(os.Stderr, "\"aru\" is already registered in Claude Code; remove it first with: claude mcp remove aru")
		return 1
	}
	run := exec.Command(claude, "mcp", "add", "--scope", *scope, "aru", "--", exe, "mcp")
	run.Stdin, run.Stdout, run.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := run.Run(); err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	return 0
}

// mcpInstallCommand 是预览与手工兜底共用的命令行展示（第二个消费者即
// claude 缺失时的提示）；真实执行不走这个字符串，argv 在 exec.Command
// 处另行构造。路径含空格时按 POSIX shell 习惯加单引号。
func mcpInstallCommand(scope, exe string) string {
	if strings.Contains(exe, " ") {
		exe = "'" + exe + "'"
	}
	return "claude mcp add --scope " + scope + " aru -- " + exe + " mcp"
}
