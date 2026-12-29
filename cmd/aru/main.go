package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/zlxlabs/agent-remote-use/client"
	"github.com/zlxlabs/agent-remote-use/gateway"
	"github.com/zlxlabs/agent-remote-use/internal/hostsvc"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/node"
)

// nodeDoctorConfigPath refuses an ambiguous Windows service lookup: the task
// name is derived from its configuration path, so a custom install may exist.
func nodeDoctorConfigPath(goos, dataDir, installedPath string, locateErr error) (string, error) {
	if dataDir != "" {
		return filepath.Abs(filepath.Join(dataDir, node.NodeConfigFilename))
	}
	if errors.Is(locateErr, node.ErrNodeServiceNotFound) {
		if goos == "windows" {
			return "", errors.New("node-config-unresolved: specify --data-dir for the node data directory or --desktop-bin for the desktop program")
		}
		return doctorDefaultNodeConfigPath()
	}
	return installedPath, locateErr
}

func main() {
	os.Exit(run(os.Args[1:]))
}

// taskRunExitCode 只在真实任务 context 的正常父退出与纯 Canceled 同现时返回 0。
func taskRunExitCode(ctx context.Context, runErr error) (int, error) {
	cause := context.Cause(ctx)
	if cause == context.Canceled && runErr == context.Canceled {
		return 0, nil
	}
	if cause == context.Canceled {
		return 1, runErr
	}
	if cause != nil && runErr != nil && runErr != context.Canceled {
		return 1, errors.Join(cause, runErr)
	}
	if cause != nil {
		return 1, cause
	}
	return 1, runErr
}

func extraHelpOps() []client.Op {
	return []client.Op{
		{Use: "gateway init", Summary: "Initialize gateway data and print the admin token."},
		{Use: "gateway run", Summary: "Run the gateway HTTP server."},
		{Use: "gateway tls-pin", Summary: "Print the pin of the gateway TLS identity in a data directory."},
		{Use: "node run", Summary: "Run a device node and connect to the gateway."},
		{Use: "node doctor", Summary: "Check desktop permissions and print a JSON report."},
		{Use: "node request-permissions", Summary: "Request macOS permissions needed by the node."},
		{Use: "version", Summary: "Print aru and protocol version."},
		{Use: "join", Summary: "Join a gateway with an invite string read from stdin and write a node config."},
		{Use: "up", Summary: "Prepare local gateway state; use --run for foreground or --install for a user service."},
		{Use: "pair", Summary: "Create a device invitation and confirm pending pairings."},
		{Use: "mcp install", Summary: "Register aru as a Claude Code MCP server (preview, then confirm)."},
		{Use: "doctor", Summary: "Read-only self-check for the local controller or node role; --device <name> --test runs one first closed loop."},
		{Use: "leave", Summary: "Remove this device from the gateway and uninstall its local node service and node files."},
	}
}

func wantsHelp(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		if a == "--help" || a == "-h" {
			return true
		}
	}
	return false
}

func parseOrHelp(fs *flag.FlagSet, use, summary string, args []string) int {
	return parseOrHelpTo(os.Stdout, fs, use, summary, args)
}

func parseOrHelpTo(stdout io.Writer, fs *flag.FlagSet, use, summary string, args []string) int {
	if wantsHelp(args) {
		fmt.Fprintf(stdout, "usage: aru %s\n\n%s\n", use, summary)
		fs.SetOutput(stdout)
		fs.PrintDefaults()
		return 0
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	return -1
}

func run(args []string) int {
	client.InviteRelease = version
	if len(args) == 0 || (len(args) == 1 && (args[0] == "--help" || args[0] == "-h" || args[0] == "help")) {
		client.WriteRootHelp(os.Stdout, extraHelpOps())
		return 0
	}
	switch args[0] {
	case "version":
		if wantsHelp(args[1:]) {
			client.WriteOpHelp(os.Stdout, extraHelpOps()[6])
			return 0
		}
		return runVersion()
	case "gateway":
		return runGateway(args[1:])
	case "node":
		return runNode(args[1:])
	case "join":
		return runJoin(args[1:])
	case "up":
		return runUp(args[1:])
	case "pair":
		return runPair(args[1:])
	case "doctor":
		return runDoctor(args[1:])
	case "leave":
		return runLeave(args[1:])
	case "mcp":
		// `aru mcp` 本体是 client 操作表里的 stdio MCP 服务入口；只截走
		// install 子命令，无子命令时行为不变。
		if len(args) > 1 && args[1] == "install" {
			return runMCPInstall(args[2:])
		}
		return client.RunCLI(args)
	default:
		return client.RunCLI(args)
	}
}

// runJoin 是设备端配对入口（M1 契约 §5）：邀请串只从 stdin 读（不接受 argv，
// 避免进 shell 历史），版本一致性在 DecodeInvite 里与本机 aru 比对；数据目录
// 可写自检在 node.Join 里、redeem 之前完成。秘密与会话密钥只经内存，不进
// 日志；stdout 只打印状态与下一步命令。stdin 是终端时向 stderr 打印一行提示
// 并只读一行（到换行为止，回车即继续，U1）；不是终端时保持 io.ReadAll 原行
// 为，管道/重定向用例不变。默认写完配置后安装常驻服务；
// --no-service 跳过安装、只打手工命令（M1 行为）。本机 agent-desktop 的
// 定位规则：aru 可执行文件同目录下的 agent-desktop（Windows agent-desktop.exe），
// 存在则申报 desktop 并写进 node.json 的 desktop_bin，不存在只申报 echo。
func runJoin(args []string) int {
	return runJoinWithIO(args, os.Stdin, os.Stdout, os.Stderr, stdinIsTerminal)
}

func runJoinWithIO(args []string, stdin io.Reader, stdout, stderr io.Writer, isTerminal func() bool) int {
	fs := flag.NewFlagSet("join", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := fs.String("data-dir", "", "node data directory (default per-OS)")
	deviceName := fs.String("device-name", "", "device name to register as (default hostname)")
	noService := fs.Bool("no-service", false, "skip installing the persistent service; print the manual run command instead")
	allowExec := fs.Bool("allow-exec", false, "allow the exec adapter")
	allowFS := fs.Bool("allow-fs", false, "allow the fs companion resource")
	preset := fs.String("preset", "ui", "permission preset: ui (default) or full; full implies --allow-exec and --allow-fs")
	envPath := fs.String("env-path", "", "PATH for node subprocesses (default: existing node.json path or current PATH)")
	if code := parseOrHelpTo(stdout, fs, "join", extraHelpOps()[7].Summary, args); code >= 0 {
		return code
	}
	joinPresetFlags := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { joinPresetFlags[f.Name] = true })
	presetExec, presetFS, presetErr := resolvePreset(*preset, *allowExec, *allowFS, joinPresetFlags["allow-exec"], joinPresetFlags["allow-fs"])
	if presetErr != nil {
		fmt.Fprintln(stderr, presetErr.Error())
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, "join reads the invite string from stdin; it does not accept command-line arguments")
		return 2
	}
	var inviteRaw []byte
	if isTerminal() {
		fmt.Fprintln(stderr, "粘贴邀请串后按回车继续：")
		line, readErr := bufio.NewReader(stdin).ReadString('\n')
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			fmt.Fprintln(stderr, readErr.Error())
			return 1
		}
		inviteRaw = []byte(line)
	} else {
		raw, readErr := io.ReadAll(stdin)
		if readErr != nil {
			fmt.Fprintln(stderr, readErr.Error())
			return 1
		}
		inviteRaw = raw
	}
	invite, err := client.DecodeInvite(strings.TrimSpace(string(inviteRaw)))
	if err != nil {
		fmt.Fprintln(stderr, err.Error())
		return 1
	}
	name := *deviceName
	if name == "" {
		host, hostErr := os.Hostname()
		if hostErr != nil {
			fmt.Fprintln(stderr, hostErr.Error())
			return 1
		}
		name = host
	}
	dir := *dataDir
	if dir == "" {
		dir, err = node.DefaultNodeDataDir()
		if err != nil {
			fmt.Fprintln(stderr, err.Error())
			return 1
		}
	}
	dir, err = filepath.Abs(dir)
	if err != nil {
		fmt.Fprintln(stderr, err.Error())
		return 1
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		fmt.Fprintln(stderr, err.Error())
		return 1
	}
	if dir, err = resolveWindowsInstallDir(dir); err != nil {
		fmt.Fprintln(stderr, err.Error())
		return 1
	}
	// R4-1：config 文件本身也可能是跨目录别名；CLI 层先解析一次，使字节 1 的
	// 目录与 join 内部锁/发布身份一致（join 内部再解析一次是幂等的）。
	// R5-1：Windows join 要求最终文件名精确为 node.json。
	canonicalConfig, err := resolveWindowsJoinConfig(filepath.Join(dir, node.NodeConfigFilename))
	if err != nil {
		fmt.Fprintln(stderr, err.Error())
		return 1
	}
	dir = filepath.Dir(canonicalConfig)
	releaseLifecycle, err := acquireLifecycleLock(dir)
	if err != nil {
		fmt.Fprintln(stderr, err.Error())
		return 1
	}
	// agent-desktop 定位与申报先于 redeem：offered_resources 进兑换请求。
	// os.Executable 失败则服务安装与 desktop 定位都无从谈起，fail fast。
	joinFlags := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { joinFlags[f.Name] = true })
	exe, exeErr := os.Executable()
	if exeErr != nil {
		fmt.Fprintln(stderr, exeErr.Error())
		return applyLifecycleRelease(releaseLifecycle, stderr, 1)
	}
	if canonExe, canonErr := resolveWindowsInstallConfig(exe); canonErr != nil {
		fmt.Fprintln(stderr, canonErr.Error())
		return applyLifecycleRelease(releaseLifecycle, stderr, 1)
	} else {
		exe = canonExe
	}
	desktopBin := node.FindDesktopBin(exe)
	offered := []string{"echo"}
	if desktopBin != "" {
		offered = append(offered, lease.ResourceDesktop)
	}
	// conhost 绝对路径与节点父身份校验同源（GetSystemDirectory，#303 独立审
	// 查 F4）；非 Windows 为空串，node 用缺省值。解析失败 fail loud。
	systemDir, systemDirErr := windowsSystemDir()
	if systemDirErr != nil {
		fmt.Fprintln(stderr, systemDirErr.Error())
		return applyLifecycleRelease(releaseLifecycle, stderr, 1)
	}
	res, err := node.Join(node.JoinOptions{
		Addrs:      invite.Addrs,
		Pin:        invite.Pin,
		PairingID:  invite.PairingID,
		Secret:     invite.Secret,
		DeviceName: name,
		Offered:    offered,
		DataDir:    dir,
		DesktopBin: desktopBin,
		AllowExec:  presetExec,
		AllowFS:    presetFS,
		EnvPath:    *envPath,
		EnvPathSet: joinFlags["env-path"],
		NoService:  *noService,
		Out:        stdout,
		// Windows 生命周期注入（#303）：join 前置核验与 StopAndLock 用真实
		// schtasks 出口；锁与 leave 共用 acquireNodeLockWait（取得后持有）。
		// conhost 绝对路径取 GetSystemDirectory（#303 独立审查 F4，与父校验
		// 同源）。darwin/linux 流程不读这三个字段。
		Runner:      hostsvc.ExecCommandRunner{},
		LockAcquire: acquireNodeLockWait,
		SystemDir:   systemDir,
	})
	if err != nil {
		fmt.Fprintln(stderr, err.Error())
		// 配置已写而服务安装失败时，Join 会带出非空 result：补一行手工命令。
		if res != nil && res.ConfigPath != "" {
			fmt.Fprintf(stderr, "aru node run --config %s\n", res.ConfigPath)
		}
		return applyLifecycleRelease(releaseLifecycle, stderr, 1)
	}
	return applyLifecycleRelease(releaseLifecycle, stderr, 0)
}

// resolvePreset 把 --preset 展开为 allow-exec/allow-fs 生效值（#313）：
// ui（默认）不改变显式标志；full 同时启用两项，与显式关闭任一项矛盾时报错；
// 非法值拒绝。安全默认值不变：full 必须显式指定，绝不静默放权。
func resolvePreset(preset string, allowExec, allowFS, execSet, fsSet bool) (bool, bool, error) {
	switch preset {
	case "ui":
		return allowExec, allowFS, nil
	case "full":
		if (execSet && !allowExec) || (fsSet && !allowFS) {
			return false, false, fmt.Errorf("--preset full conflicts with explicit --allow-exec=false/--allow-fs=false")
		}
		return true, true, nil
	default:
		return false, false, fmt.Errorf("--preset must be ui or full, got %q", preset)
	}
}

func runGateway(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: aru gateway <init|run|tls-pin>")
		return 2
	}
	switch args[0] {
	case "init":
		{
			fs := flag.NewFlagSet("gateway init", flag.ContinueOnError)
			dataDir := fs.String("data-dir", "", "gateway data directory")
			if code := parseOrHelp(fs, "gateway init", extraHelpOps()[0].Summary, args[1:]); code >= 0 {
				return code
			}
			if *dataDir == "" {
				fmt.Fprintln(os.Stderr, "gateway init requires --data-dir")
				return 2
			}
			tok, err := gateway.Init(*dataDir)
			if err != nil {
				fmt.Fprintln(os.Stderr, err.Error())
				return 1
			}
			fmt.Println(tok)
			return 0
		}
	case "run":
		{
			fs := flag.NewFlagSet("gateway run", flag.ContinueOnError)
			listen := &stringList{}
			fs.Var(listen, "listen", "listen address; may be repeated")
			listenTLS := &stringList{}
			fs.Var(listenTLS, "listen-tls", "listen address always served over TLS (same identity as --tls); may be repeated; lets HTTP and HTTPS run side by side while migrating to TLS")
			dataDir := fs.String("data-dir", "", "gateway data directory")
			storageLimit := fs.Int64("storage-limit", 0, "storage limit in bytes, default 20GiB")
			tlsEnabled := fs.Bool("tls", false, "serve HTTPS with a self-generated long-lived identity (key and cert under <data-dir>/tls/)")
			if code := parseOrHelp(fs, "gateway run", extraHelpOps()[1].Summary, args[1:]); code >= 0 {
				return code
			}
			if err := gateway.Run(listen.values, listenTLS.values, *dataDir, *storageLimit, *tlsEnabled); err != nil {
				fmt.Fprintln(os.Stderr, err.Error())
				return 1
			}
			return 0
		}
	case "tls-pin":
		{
			fs := flag.NewFlagSet("gateway tls-pin", flag.ContinueOnError)
			dataDir := fs.String("data-dir", "", "gateway data directory")
			if code := parseOrHelp(fs, "gateway tls-pin", extraHelpOps()[2].Summary, args[1:]); code >= 0 {
				return code
			}
			if *dataDir == "" {
				fmt.Fprintln(os.Stderr, "gateway tls-pin requires --data-dir")
				return 2
			}
			pin, err := gateway.TLSPin(*dataDir)
			if err != nil {
				fmt.Fprintln(os.Stderr, err.Error())
				return 1
			}
			fmt.Println(pin)
			return 0
		}
	default:
		if args[0] == "--help" || args[0] == "-h" {
			client.WriteHelpList(os.Stdout, "aru gateway <init|run|tls-pin>", extraHelpOps()[:3])
			return 0
		}
		fmt.Fprintln(os.Stderr, "usage: aru gateway <init|run|tls-pin>")
		return 2
	}
}

type stringList struct {
	values []string
}

func (s *stringList) String() string { return strings.Join(s.values, ",") }
func (s *stringList) Set(value string) error {
	s.values = append(s.values, value)
	return nil
}

// splitFlagList 把逗号分隔的 flag 值拆成列表（--fs-root 支持重复或逗号分隔）。
func splitFlagList(v string) []string {
	var out []string
	for _, part := range strings.Split(v, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

func resolveNodeToken(flagToken, envToken string) string {
	if flagToken != "" {
		return flagToken
	}
	return envToken
}

func runNode(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: aru node <run|doctor|request-permissions>")
		return 2
	}
	switch args[0] {
	case "run":
		fs := flag.NewFlagSet("node run", flag.ContinueOnError)
		gw := fs.String("gateway", "", "gateway URL")
		token := fs.String("token", "", "node token (env ARU_TOKEN)")
		device := fs.String("device", "", "device name this node registers as")
		dataDir := fs.String("data-dir", "", "node data directory")
		config := fs.String("config", "", "node config file written by 'aru join'; explicit flags must agree with it")
		enableEcho := fs.Bool("enable-echo", false, "enable the echo adapter")
		desktopBinFlag := fs.String("desktop-bin", "", "path to the agent-desktop binary")
		allowExecFlag := fs.Bool("allow-exec", false, "allow the exec adapter")
		allowFSFlag := fs.Bool("allow-fs", false, "allow the fs companion resource")
		preset := fs.String("preset", "ui", "permission preset: ui (default) or full; full implies --allow-exec and --allow-fs")
		fsRootFlag := &stringList{}
		fs.Var(fsRootFlag, "fs-root", "allowed fs root directory; may be repeated or comma-separated")
		gatewayPin := fs.String("gateway-pin", "", "gateway TLS pin, sha256:<64 hex>; refuse to connect without a matching certificate (env ARU_GATEWAY_PIN)")
		taskRun := fs.Bool(strings.TrimPrefix(node.TaskRunFlag, "--"), false, "internal: launched by the Windows scheduled task (follow parent process, log into the data dir)")
		if code := parseOrHelp(fs, "node run", extraHelpOps()[3].Summary, args[1:]); code >= 0 {
			return code
		}
		if *taskRun && *config == "" {
			fmt.Fprintln(os.Stderr, "--from-task requires --config")
			return 2
		}
		nodeToken := resolveNodeToken(*token, os.Getenv("ARU_TOKEN"))
		pin := *gatewayPin
		if pin == "" {
			pin = os.Getenv("ARU_GATEWAY_PIN")
		}
		gatewayURL := *gw
		deviceName := *device
		withEcho := *enableEcho
		desktopBin := *desktopBinFlag
		var fsRoots, legacyFSRoots []string
		for _, v := range fsRootFlag.values {
			fsRoots = append(fsRoots, splitFlagList(v)...)
		}
		nodeDataDir := *dataDir
		runCtx := context.Background()
		var nodeConfig *node.NodeConfigFile
		setFlags := map[string]bool{}
		fs.Visit(func(f *flag.Flag) { setFlags[f.Name] = true })
		allowExec, allowFS, presetErr := resolvePreset(*preset, *allowExecFlag, *allowFSFlag, setFlags["allow-exec"], setFlags["allow-fs"])
		if presetErr != nil {
			fmt.Fprintln(os.Stderr, presetErr.Error())
			return 2
		}
		if setFlags["preset"] && *preset == "full" {
			// full 展开为显式 allow-exec/allow-fs 参与 --config 合并：旧
			// node.json 的 false 与之冲突报错，不自动升级（#313）。
			setFlags["allow-exec"] = true
			setFlags["allow-fs"] = true
		}
		if *config != "" {
			configPath, err := filepath.Abs(*config)
			if err != nil {
				fmt.Fprintln(os.Stderr, err.Error())
				return 1
			}
			if configPath, err = resolveWindowsInstallConfig(configPath); err != nil {
				fmt.Fprintln(os.Stderr, err.Error())
				return 1
			}
			configDataDir := filepath.Dir(configPath)
			// 任务模式在读取配置之前接管 stdout/stderr：坏配置也进任务日志。
			if *taskRun {
				ctx, err := startTaskRunFn(configDataDir)
				if err != nil {
					fmt.Fprintln(os.Stderr, err.Error())
					return 1
				}
				runCtx = ctx
			}
			// 准入：字节 0 先于读配置/封存/网络。不显式 release，包级引用防 GC，
			// 内核在进程 rundown 时释放。任务模式取锁后同步复查父句柄。
			if nodeLockAdmissionEnabled {
				if err := holdNodeAdmissionLock(configDataDir); err != nil {
					fmt.Fprintln(os.Stderr, admissionDenial(err).Error())
					return 1
				}
				if *taskRun {
					if err := recheckTaskParentAfterLock(); err != nil {
						fmt.Fprintln(os.Stderr, err.Error())
						return 1
					}
				}
			}
			// R4-1：Windows 准入锁与启动身份都用解析后的 configPath，读配置必须同源；
			// 非 Windows 保留原 *config 读盘语义（避免 filepath.Abs 提前抹掉 link/..）。
			readConfigPath := *config
			if nodeLockAdmissionEnabled {
				readConfigPath = configPath
			}
			cfg, err := node.ReadNodeConfig(readConfigPath)
			if err != nil {
				fmt.Fprintln(os.Stderr, err.Error())
				return 1
			}
			if nodeLockAdmissionEnabled {
				if err := checkTokenSeal(cfg); err != nil {
					fmt.Fprintln(os.Stderr, err.Error())
					return 1
				}
			}
			nodeDataDir = configDataDir
			nodeConfig = cfg
			if setFlags["data-dir"] && filepath.Clean(*dataDir) != filepath.Clean(configDataDir) {
				fmt.Fprintf(os.Stderr, "--data-dir %q conflicts with --config data directory %q; pass only one, or make them equal\n", *dataDir, configDataDir)
				return 1
			}
			merged, mergeErr := node.MergeNodeConfig(cfg, node.NodeRunFlags{
				Gateway: *gw, GatewayPin: *gatewayPin, Device: *device, Token: *token, DesktopBin: *desktopBinFlag,
				AllowExec: allowExec, AllowFS: allowFS, FSRoots: fsRoots, Set: setFlags,
			})
			if mergeErr != nil {
				fmt.Fprintln(os.Stderr, mergeErr.Error())
				return 1
			}
			gatewayURL, pin, deviceName, nodeToken = merged.Gateway, merged.Pin, merged.Device, merged.Token
			desktopBin, allowExec, allowFS, fsRoots = merged.DesktopBin, merged.AllowExec, merged.AllowFS, merged.FSRoots
			legacyFSRoots = merged.LegacyFSRoots
			if slices.Contains(cfg.Resources, "echo") {
				withEcho = true
			}
		} else if nodeLockAdmissionEnabled && setFlags["data-dir"] {
			abs, err := filepath.Abs(*dataDir)
			if err != nil {
				fmt.Fprintln(os.Stderr, err.Error())
				return 1
			}
			nodeDataDir = abs
			if nodeDataDir, err = resolveWindowsInstallDir(nodeDataDir); err != nil {
				fmt.Fprintln(os.Stderr, err.Error())
				return 1
			}
			if err := holdNodeAdmissionLock(nodeDataDir); err != nil {
				fmt.Fprintln(os.Stderr, admissionDenial(err).Error())
				return 1
			}
			if err := checkDataDirSeal(nodeDataDir); err != nil {
				fmt.Fprintln(os.Stderr, err.Error())
				return 1
			}
		}
		if nodeToken == "" {
			fmt.Fprintln(os.Stderr, "node run requires --token or ARU_TOKEN")
			return 2
		}
		if err := node.ApplyNodeConfigPath(nodeConfig); err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			return 1
		}
		n, err := node.New(node.Config{
			GatewayURL:    gatewayURL,
			Token:         nodeToken,
			Device:        deviceName,
			DataDir:       nodeDataDir,
			EnableEcho:    withEcho,
			DesktopBin:    desktopBin,
			AllowExec:     allowExec,
			AllowFS:       allowFS,
			FSRoots:       fsRoots,
			LegacyFSRoots: legacyFSRoots,
			GatewayPin:    pin,
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			return 1
		}
		if err := n.Run(runCtx); err != nil {
			code, fail := 1, err
			if *taskRun {
				code, fail = taskRunExitCode(runCtx, err)
			}
			if code != 0 {
				fmt.Fprintln(os.Stderr, fail.Error())
				return code
			}
		}
		return 0
	case "doctor":
		fs := flag.NewFlagSet("node doctor", flag.ContinueOnError)
		bin := fs.String("desktop-bin", "", "path to the agent-desktop binary")
		dataDir := fs.String("data-dir", "", "node data directory")
		if code := parseOrHelp(fs, "node doctor", extraHelpOps()[4].Summary, args[1:]); code >= 0 {
			return code
		}
		source := "argument"
		if *bin == "" {
			deps := newDoctorDeps()
			var installedPath string
			var locateErr error
			if *dataDir == "" {
				// The shared locator uses node.InstalledNodeConfigPath without discarding errors.
				installedPath, locateErr = doctorInstalledNodeConfigPath(deps)
			}
			cfgPath, err := nodeDoctorConfigPath(deps.goos, *dataDir, installedPath, locateErr)
			if err != nil {
				fmt.Fprintln(os.Stderr, err.Error())
				return 1
			}
			cfg, err := node.ReadNodeConfig(cfgPath)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				fmt.Fprintln(os.Stderr, err.Error())
				return 1
			}
			source = "sibling"
			if cfg != nil && cfg.DesktopBin != "" {
				*bin, source = cfg.DesktopBin, "node.json"
			}
		}
		rep, err := node.Doctor(*bin)
		if err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			return 1
		}
		rep.DesktopSource = source
		enc := json.NewEncoder(os.Stdout)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(rep); err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			return 1
		}
		if !rep.OK {
			return 1
		}
		return 0
	case "request-permissions":
		fs := flag.NewFlagSet("node request-permissions", flag.ContinueOnError)
		dataDir := fs.String("data-dir", "", "node data directory")
		if code := parseOrHelp(fs, "node request-permissions", extraHelpOps()[5].Summary, args[1:]); code >= 0 {
			return code
		}
		if *dataDir == "" {
			fmt.Fprintln(os.Stderr, "node request-permissions requires --data-dir")
			return 2
		}
		return node.RequestPermissions(*dataDir)
	default:
		if args[0] == "--help" || args[0] == "-h" {
			client.WriteHelpList(os.Stdout, "aru node <run|doctor|request-permissions>", extraHelpOps()[3:6])
			return 0
		}
		fmt.Fprintln(os.Stderr, "usage: aru node <run|doctor|request-permissions>")
		return 2
	}
}
