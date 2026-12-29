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
	"github.com/zlxlabs/agent-remote-use/internal/hostsvc"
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
		runner: hostsvc.ExecCommandRunner{}, remove: leaveRemoteRemove,
	}
}

func leaveRemoteRemove(gateway, pin, token string) error {
	var out map[string]string
	return (&client.Client{Gateway: gateway, Pin: pin, Token: token}).Do("POST", "/v1/node/leave", map[string]string{}, &out)
}

func runLeave(args []string) int {
	return runLeaveWithDeps(args, newLeaveDeps(), os.Stdout, os.Stderr)
}

func runLeaveWithDeps(args []string, deps leaveDeps, stdout, stderr io.Writer) (code int) {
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
	// R4-1：locate 只保证是绝对路径，config 本身还可能是跨目录别名。字节 1、
	// 字节 0、任务归属与清理必须共用解析后的同一身份；否则锁停在别名目录而
	// 真实节点的字节 0 仍被占用，leave 会在节点未退出时报告成功。
	if configPath, err = resolveWindowsInstallConfig(configPath); err != nil {
		fmt.Fprintln(stderr, err.Error())
		return 1
	}
	releaseLifecycle, err := acquireLifecycleLock(filepath.Dir(configPath))
	if err != nil {
		fmt.Fprintln(stderr, err.Error())
		return 1
	}
	defer func() {
		code = applyLifecycleRelease(releaseLifecycle, stderr, code)
	}()
	cfg, err := node.ReadNodeConfig(configPath)
	if err != nil {
		fmt.Fprintln(stderr, err.Error())
		return 1
	}
	var token string
	sealed := false
	missingTokens := false
	if deps.goos == "windows" {
		// 副作用前的只读核验（#303）：旧版固定任务名在册 → legacy fail loud
		// （PR1 不迁移）；查询故障也 fail loud（这里是「不碰旧安装」守卫，
		// 不是退出证明）。守卫之后才允许封存。
		if _, err := node.InspectWindowsInstall(deps.runner, filepath.Dir(configPath), configPath); err != nil {
			fmt.Fprintln(stderr, err.Error())
			return 1
		}
		token, sealed, err = readLeaveToken(cfg)
		if err != nil {
			if !errors.Is(err, errLeaveTokensMissing) {
				fmt.Fprintln(stderr, err.Error())
				return 1
			}
			// 两份令牌都缺失且 config 仍在：上次中断停在删 config 之前。
			// 零远端请求，仍持锁清理，最终 rc1 + 补偿提示。
			missingTokens = true
		}
		leavePauseAfterReadToken()
		// 封存 = 启动准入撤销（副作用起点）：node.token 改名 .leaving 后，
		// 任何迟到启动的节点都会被准入拒绝，无法联网。已封存（中断重跑）跳过。
		if !missingTokens && !sealed {
			if err := os.Rename(cfg.TokenFile, cfg.TokenFile+node.NodeTokenLeavingSuffix); err != nil {
				fmt.Fprintf(stderr, "seal node token %s: %v\n", cfg.TokenFile, err)
				return 1
			}
		}
	} else {
		token, err = node.ReadNodeToken(cfg)
		if errors.Is(err, os.ErrNotExist) {
			missingTokens = true
		} else if err != nil {
			fmt.Fprintln(stderr, err.Error())
			return 1
		}
		leavePauseAfterReadToken()
	}
	var removeErr error
	if !missingTokens {
		removeErr = deps.remove(cfg.Gateway, cfg.GatewayPin, token)
		if proto.Is(removeErr, proto.UNAUTHORIZED) {
			fmt.Fprintln(stdout, "控制端已吊销该节点令牌，继续本地卸载")
			removeErr = nil
		} else if removeErr != nil && !leaveGatewayUnreachable(removeErr) {
			fmt.Fprintln(stderr, removeErr.Error())
			// Windows 必须先封存以拒绝迟到启动；明确拒绝时只撤销本次封存，
			// 不解封上一次中断留下的令牌。恢复仍在生命周期锁内。
			if deps.goos == "windows" && !sealed {
				if err := os.Rename(cfg.TokenFile+node.NodeTokenLeavingSuffix, cfg.TokenFile); err != nil {
					fmt.Fprintf(stderr, "restore node token %s: %v\n", cfg.TokenFile, err)
				}
			}
			return 1
		}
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
	uninstall := true
	if deps.goos == "windows" {
		// Windows 卸载：StopAndLock 取锁后重查系统归属决定 /Delete；副本、
		// .leaving 与 config 均在持锁窗口内清理；node.lock 文件保留。
		uninstallOpts.ConfigPath = configPath
		uninstallOpts.LockAcquire = acquireNodeLockWait
		uninstallOpts.StopDeadline = deps.stopDeadline
		uninstallOpts.Cleanup = func() error {
			leaving := cfg.TokenFile + node.NodeTokenLeavingSuffix
			if err := os.Remove(leaving); err != nil && !os.IsNotExist(err) {
				return fmt.Errorf("remove %s: %v", leaving, err)
			}
			if err := os.Remove(configPath); err != nil && !os.IsNotExist(err) {
				return fmt.Errorf("remove node config %s: %v", configPath, err)
			}
			return nil
		}
	} else {
		// Unix 用户服务名固定，--config 可能选中另一份 node.json。
		installedConfig, err := node.InstalledNodeConfigPath(node.ServiceLocator{
			Goos: deps.goos, HomeDir: home, Runner: deps.runner,
		})
		switch {
		case errors.Is(err, node.ErrNodeServiceNotFound):
			uninstall = false
		case err != nil:
			fmt.Fprintf(stderr, "leave-cleanup-failed: 无法核对已安装节点服务：%v\n", err)
			return 1
		case filepath.Clean(installedConfig) != filepath.Clean(configPath):
			fmt.Fprintf(stderr, "已安装节点服务使用配置 %q，与待退出配置 %q 不匹配；未卸载服务\n", installedConfig, configPath)
			uninstall = false
		}
	}
	if uninstall {
		if err := node.UninstallNodeService(uninstallOpts); err != nil {
			fmt.Fprintf(stderr, "leave-cleanup-failed: %v\n", err)
			return 1
		}
	}
	if deps.goos != "windows" {
		if !missingTokens {
			if err := os.Remove(cfg.TokenFile); err != nil {
				fmt.Fprintf(stderr, "remove node token file %s: %v\n", cfg.TokenFile, err)
				return 1
			}
		}
		if err := os.Remove(configPath); err != nil {
			fmt.Fprintf(stderr, "remove node config %s: %v\n", configPath, err)
			return 1
		}
	}
	retained := leaveRetainedDirectories(dataDir, filepath.Dir(cfg.TokenFile))
	if removeErr != nil || missingTokens {
		fmt.Fprintln(stderr, "本地已移除，控制端仍待吊销")
		fmt.Fprintf(stderr, "控制端补偿命令：aru admin device remove --name %s\n", cfg.Device)
		fmt.Fprintf(stderr, "保留数据目录：%s\n", joinDirectories(retained))
		return 1
	}
	fmt.Fprintf(stdout, "设备 %s 已退出。保留数据目录：%s\n", cfg.Device, joinDirectories(retained))
	return 0
}

// errLeaveTokensMissing 表示 node.token 与 .leaving 都不存在。Windows 可重跑
// 分支把它当上次中断：零远端请求，仍持锁清理，最终 rc1。非 Windows 不使用。
var errLeaveTokensMissing = errors.New("node token and its seal are both missing")

// readLeaveToken 读待吊销令牌：node.token 优先；中断重跑（上次 leave 已
// 封存）用 node.token.leaving 兑底。两者皆缺 → errLeaveTokensMissing；
// 读到了但解不开/为空 → 原样上抛。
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
	return "", false, fmt.Errorf("%w (%s, %s)", errLeaveTokensMissing, cfg.TokenFile, leaving.TokenFile)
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
	// HTTP 客户端的 *url.Error 即使包装协议错误也实现 net.Error。
	var protocolErr *proto.Error
	if errors.As(err, &protocolErr) {
		return false
	}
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
