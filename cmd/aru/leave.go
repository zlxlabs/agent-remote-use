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

	"github.com/zlxlabs/agent-remote-use/client"
	"github.com/zlxlabs/agent-remote-use/node"
	"github.com/zlxlabs/agent-remote-use/proto"
)

type leaveDeps struct {
	goos   string
	home   func() (string, error)
	runner node.CommandRunner
	remove func(gateway, pin, token string) error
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
	token, err := node.ReadNodeToken(cfg)
	if err != nil {
		fmt.Fprintln(stderr, err.Error())
		return 1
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
	if err := node.UninstallNodeService(node.ServiceUninstallOptions{
		Goos: deps.goos, HomeDir: home, DataDir: dataDir, Runner: deps.runner,
	}); err != nil {
		fmt.Fprintln(stderr, err.Error())
		return 1
	}
	if err := os.Remove(cfg.TokenFile); err != nil {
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

func leaveLocateConfig(deps leaveDeps, explicit string) (string, error) {
	if explicit != "" {
		if _, err := os.ReadFile(explicit); err != nil {
			return "", fmt.Errorf("leave --config %s 不可读：%w", explicit, err)
		}
		return explicit, nil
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
