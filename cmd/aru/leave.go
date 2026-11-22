package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"time"

	"github.com/zlxlabs/agent-remote-use/client"
	"github.com/zlxlabs/agent-remote-use/node"
	"github.com/zlxlabs/agent-remote-use/proto"
)

type leaveDeps struct {
	goos   string
	home   func() (string, error)
	runner node.CommandRunner
	remove func(gateway, pin, token string) error
	// stopDeadline 压缩 windows 卸载的锁等待窗口（测试注入）；0 用默认 30s。
	stopDeadline time.Duration
}

func newLeaveDeps() leaveDeps {
	return leaveDeps{
		goos: runtime.GOOS, home: os.UserHomeDir,
		runner: upExecCommandRunner{}, remove: leaveRemoteRemove,
	}
}

func leaveRemoteRemove(gateway, pin, token string) error {
	var out map[string]string
	return (&client.Client{Gateway: gateway, Pin: pin, Token: token}).Do("POST", "/v1/node/leave", map[string]string{}, &out)
}

func runLeave(args []string) int {
	return runLeaveWithDeps(args, newLeaveDeps(), os.Stdout, os.Stderr)
}

func runLeaveWithDeps(args []string, deps leaveDeps, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("leave", flag.ContinueOnError)
	fs.SetOutput(stderr)
	config := fs.String("config", "", "node.json path (default: installed service config, then default data directory)")
	if code := parseOrHelp(fs, "leave", "Remove this device from the gateway and uninstall its local node service and node files.", args); code >= 0 {
		return code
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "leave does not accept positional arguments")
		return 2
	}
	configPath, err := leaveLocateConfig(deps, *config)
	if err != nil {
		fmt.Fprintln(stderr, err.Error())
		return 1
	}
	cfg, err := node.ReadNodeConfig(configPath)
	if err != nil {
		fmt.Fprintln(stderr, err.Error())
		return 1
	}
	var token string
	sealed := false
	if deps.goos == "windows" {
		// 副作用前的两道守卫（#303）：旧版固定任务名在册 → legacy fail loud
		// （PR1 不迁移）；查询故障也 fail loud（这里是「不碰旧安装」守卫，
		// 不是退出证明）。守卫之后才允许封存。
		legacy, err := node.LegacyWindowsNodeTaskPresent(deps.runner)
		if err != nil {
			fmt.Fprintln(stderr, err.Error())
			return 1
		}
		if legacy {
			fmt.Fprintln(stderr, node.ErrLegacyWindowsNode.Error())
			return 1
		}
		if err := node.CheckWindowsTaskDefinitionAliases(filepath.Dir(configPath), configPath); err != nil {
			fmt.Fprintln(stderr, err.Error())
			return 1
		}
		if _, err := node.VerifyWindowsTaskOwnership(deps.runner, configPath); err != nil {
			fmt.Fprintln(stderr, err.Error())
			return 1
		}
		token, sealed, err = readLeaveToken(cfg)
		if err != nil {
			fmt.Fprintln(stderr, err.Error())
			return 1
		}
		// 封存 = 启动准入撤销（副作用起点）：node.token 改名 .leaving 后，
		// 任何迟到启动的节点都会被准入拒绝，无法联网。已封存（中断重跑）跳过。
		if !sealed {
			if err := os.Rename(cfg.TokenFile, cfg.TokenFile+node.NodeTokenLeavingSuffix); err != nil {
				fmt.Fprintf(stderr, "seal node token %s: %v\n", cfg.TokenFile, err)
				return 1
			}
		}
	} else {
		token, err = node.ReadNodeToken(cfg)
		if err != nil {
			fmt.Fprintln(stderr, err.Error())
			return 1
		}
	}
	removeErr := deps.remove(cfg.Gateway, cfg.GatewayPin, token)
	if proto.Is(removeErr, proto.UNAUTHORIZED) {
		fmt.Fprintln(stdout, "控制端已吊销该节点令牌，继续本地卸载")
		removeErr = nil
	} else if removeErr != nil && !leaveGatewayUnreachable(removeErr) {
		fmt.Fprintln(stderr, removeErr.Error())
		return 1
	}

	home, err := deps.home()
	if err != nil {
		fmt.Fprintln(stderr, err.Error())
		return 1
	}
	dataDir := filepath.Dir(configPath)
	uninstallOpts := node.ServiceUninstallOptions{
		Goos: deps.goos, HomeDir: home, DataDir: dataDir, Runner: deps.runner,
	}
	if deps.goos == "windows" {
		// Windows 卸载：派生任务名 + 归属核验 + /End，限时取得 node.lock
		// 才删除派生任务与任务副本；超时 node-still-running fail loud。
		uninstallOpts.ConfigPath = configPath
		uninstallOpts.LockAcquire = acquireNodeLockWait
		uninstallOpts.StopDeadline = deps.stopDeadline
	}
	if err := node.UninstallNodeService(uninstallOpts); err != nil {
		fmt.Fprintln(stderr, err.Error())
		return 1
	}
	if deps.goos == "windows" {
		// 卸载已在持锁状态下删完派生任务与任务副本；释放锁后清理锁文件、
		// 封存令牌与 config。顺序：先解除迟到实例的封存拒绝，再删 config——
		// 中途失败的残留（.leaving）由下次 leave 重跑收敛。
		if err := os.Remove(filepath.Join(dataDir, nodeLockFilename)); err != nil && !os.IsNotExist(err) {
			fmt.Fprintf(stderr, "remove %s: %v\n", filepath.Join(dataDir, nodeLockFilename), err)
			return 1
		}
		if err := os.Remove(cfg.TokenFile + node.NodeTokenLeavingSuffix); err != nil && !os.IsNotExist(err) {
			fmt.Fprintf(stderr, "remove %s: %v\n", cfg.TokenFile+node.NodeTokenLeavingSuffix, err)
			return 1
		}
	} else if err := os.Remove(cfg.TokenFile); err != nil {
		fmt.Fprintf(stderr, "remove node token file %s: %v\n", cfg.TokenFile, err)
		return 1
	}
	if err := os.Remove(configPath); err != nil {
		fmt.Fprintf(stderr, "remove node config %s: %v\n", configPath, err)
		return 1
	}
	retained := leaveRetainedDirectories(dataDir, filepath.Dir(cfg.TokenFile))
	if removeErr != nil {
		fmt.Fprintln(stderr, "本地已移除，控制端仍待吊销")
		fmt.Fprintf(stderr, "控制端补偿命令：aru admin device remove --name %s\n", cfg.Device)
		fmt.Fprintf(stderr, "保留数据目录：%s\n", joinDirectories(retained))
		return 1
	}
	fmt.Fprintf(stdout, "设备 %s 已退出。保留数据目录：%s\n", cfg.Device, joinDirectories(retained))
	return 0
}

// readLeaveToken 读待吊销令牌：node.token 优先；中断重跑（上次 leave 已
// 封存）用 node.token.leaving 兑底。两者皆缺 → 错误（无凭据可吊销，材料
// 保留）；读到了但解不开/为空 → 原样上抛。
func readLeaveToken(cfg *node.NodeConfigFile) (token string, sealed bool, err error) {
	tok, err := node.ReadNodeToken(cfg)
	if err == nil {
		return tok, false, nil
	}
	if !os.IsNotExist(err) {
		return "", false, err
	}
	leaving := *cfg
	leaving.TokenFile = cfg.TokenFile + node.NodeTokenLeavingSuffix
	tok, err = node.ReadNodeToken(&leaving)
	if err == nil {
		return tok, true, nil
	}
	if !os.IsNotExist(err) {
		return "", false, err
	}
	return "", false, fmt.Errorf("node token %s and its seal %s are both missing; nothing to revoke (finish or clean up this install manually)",
		cfg.TokenFile, leaving.TokenFile)
}

func leaveLocateConfig(deps leaveDeps, explicit string) (string, error) {
	if explicit != "" {
		absolute, err := filepath.Abs(explicit)
		if err != nil {
			return "", err
		}
		if _, err := os.ReadFile(absolute); err != nil {
			return "", fmt.Errorf("leave --config %s 不可读：%w", absolute, err)
		}
		return absolute, nil
	}
	home, err := deps.home()
	if err != nil {
		return "", err
	}
	path, err := node.InstalledNodeConfigPath(node.ServiceLocator{
		Goos: deps.goos, HomeDir: home, Runner: deps.runner,
	})
	if err == nil {
		return path, nil
	}
	if !errors.Is(err, node.ErrNodeServiceNotFound) {
		return "", err
	}
	dir, err := node.DefaultNodeDataDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, node.NodeConfigFilename), nil
}

func leaveGatewayUnreachable(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

func leaveRetainedDirectories(dirs ...string) []string {
	var retained []string
	for _, dir := range dirs {
		dir = filepath.Clean(dir)
		if !slices.Contains(retained, dir) {
			retained = append(retained, dir)
		}
	}
	return retained
}

func joinDirectories(dirs []string) string {
	if len(dirs) == 0 {
		return "（无）"
	}
	return fmt.Sprint(dirs)
}
