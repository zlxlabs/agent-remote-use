package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/zlxlabs/agent-remote-use/gateway"
)

const (
	upCandidateEnv = "ARU_UP_CANDIDATE_IPS"
	upDefaultPort  = 8443
)

type controlConfigFile struct {
	Gateway    string `json:"gateway"`
	GatewayPin string `json:"gateway_pin"`
	TokenFile  string `json:"token_file"`
}

type controlListenFile struct {
	Listen []string `json:"listen"`
	Addrs  []string `json:"addrs"`
}

func runUp(args []string) int {
	return runUpWith(args, controlCandidateIPv4s)
}

func runUpWith(args []string, candidateIPv4s func() ([]netip.Addr, error)) int {
	return runUpWithHooks(args, candidateIPv4s, upInstallHooks{})
}

func runUpWithHooks(args []string, candidateIPv4s func() ([]netip.Addr, error), hooks upInstallHooks) int {
	fs := flag.NewFlagSet("up", flag.ContinueOnError)
	dataDir := fs.String("data-dir", "", "gateway data directory (default per-OS)")
	runGateway := fs.Bool("run", false, "run the TLS gateway in the foreground after setup")
	installGateway := fs.Bool("install", false, "install and start the TLS gateway as a user service")
	port := fs.Int("port", upDefaultPort, "HTTPS listener port")
	if code := parseOrHelp(fs, "up", "Prepare local gateway state; use --run for foreground service or --install for a user service.", args); code >= 0 {
		return code
	}
	if *runGateway && *installGateway {
		fmt.Fprintln(os.Stderr, "--install and --run are mutually exclusive")
		return 2
	}
	if runtime.GOOS == "windows" {
		fmt.Fprintln(os.Stderr, "aru up is not supported on Windows control hosts")
		return 2
	}
	dir := *dataDir
	if dir == "" {
		var err error
		dir, err = defaultGatewayDataDir()
		if err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			return 1
		}
	}
	if *port < 1 || *port > 65535 {
		fmt.Fprintln(os.Stderr, "--port must be between 1 and 65535")
		return 2
	}
	ips, err := candidateIPv4s()
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	listen := make([]string, 0, len(ips))
	addrs := make([]string, 0, len(ips))
	for _, ip := range ips {
		hostPort := net.JoinHostPort(ip.String(), fmt.Sprint(*port))
		listen = append(listen, hostPort)
		addrs = append(addrs, "https://"+hostPort)
	}
	configPath, err := controlConfigPath()
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	config, exists, err := readControlConfig(configPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	tokenPath := filepath.Join(dir, "agent.token")
	if exists {
		tokenPath = resolvedTokenPath(configPath, config.TokenFile)
	}
	absTokenPath, err := filepath.Abs(tokenPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	if exists {
		if !slices.Contains(addrs, config.Gateway) {
			fmt.Fprintln(os.Stderr, "existing config.json gateway is not in the current listener addresses; refusing to overwrite it")
			return 1
		}
		existingPin, err := gateway.TLSPin(dir)
		if err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			return 1
		}
		if config.GatewayPin != existingPin {
			fmt.Fprintln(os.Stderr, "existing config.json pin does not match the gateway TLS identity; refusing to overwrite it")
			return 1
		}
	}
	pin, err := gateway.ReconcileLocal(dir, absTokenPath, listen, addrs)
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	if !exists {
		config = controlConfigFile{Gateway: addrs[0], GatewayPin: pin, TokenFile: absTokenPath}
		if err := writeControlConfig(configPath, config); err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			return 1
		}
	}
	if *installGateway {
		logPath, err := installUpGatewayService(dir, hooks)
		if err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			return 1
		}
		fmt.Fprintf(os.Stdout, "aru gateway service installed; waiting for %s\n", config.Gateway)
		readyConfig := config
		readyConfig.TokenFile = resolvedTokenPath(configPath, config.TokenFile)
		if err := waitUpGatewayReady(readyConfig, logPath, hooks); err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			return 1
		}
		fmt.Fprintf(os.Stdout, "aru gateway service ready at %s\n", config.Gateway)
		return 0
	}
	if *runGateway {
		// U1：与非前台模式相同的提示行，打印于进入前台网关之前——README
		// 推荐路径（aru up --run）此前漏掉该提示。
		fmt.Fprintln(os.Stdout, "to use aru MCP from Claude Code, run: aru mcp install")
		if err := gateway.Run(listen, nil, dir, 0, true); err != nil {
			fmt.Fprintln(os.Stderr, err.Error())
			return 1
		}
		return 0
	}
	fmt.Fprintf(os.Stdout, "aru gateway prepared in %s\n", dir)
	fmt.Fprintf(os.Stdout, "to use aru MCP from Claude Code, run: aru mcp install\n")
	return 0
}

func defaultGatewayDataDir() (string, error) {
	if runtime.GOOS == "darwin" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, "Library", "Application Support", "aru", "gateway"), nil
	}
	if runtime.GOOS == "windows" {
		return "", errors.New("aru up is not supported on Windows control hosts")
	}
	base := os.Getenv("XDG_DATA_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		base = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(base, "aru", "gateway"), nil
}

func controlConfigPath() (string, error) {
	if base := os.Getenv("XDG_CONFIG_HOME"); base != "" {
		return filepath.Join(base, "aru", "config.json"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "aru", "config.json"), nil
}

func readControlConfig(path string) (controlConfigFile, bool, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return controlConfigFile{}, false, nil
	}
	if err != nil {
		return controlConfigFile{}, false, err
	}
	var config controlConfigFile
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&config); err != nil {
		return controlConfigFile{}, false, fmt.Errorf("invalid %s: %w", path, err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			return controlConfigFile{}, false, fmt.Errorf("invalid %s: trailing content after JSON object", path)
		}
		return controlConfigFile{}, false, fmt.Errorf("invalid %s: %w", path, err)
	}
	if config.Gateway == "" || config.GatewayPin == "" || config.TokenFile == "" {
		return controlConfigFile{}, false, fmt.Errorf("existing %s must contain gateway, gateway_pin and token_file", path)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return controlConfigFile{}, false, err
	}
	if err := os.Chmod(filepath.Dir(path), 0o700); err != nil {
		return controlConfigFile{}, false, err
	}
	return config, true, nil
}

func writeControlConfig(path string, config controlConfigFile) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if err := os.Chmod(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(config)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}

type controlInterfaceAddresses struct {
	name      string
	addresses []string
}

type controlInterfaceEnumerator func() ([]controlInterfaceAddresses, error)

var virtualBridgeInterfacePrefixes = []string{
	"docker", "br-", "veth", "virbr", "cni", "flannel", "cali", "vmnet", "vboxnet", "podman", "lxc", "lxd", "bridge",
}

func controlCandidateIPv4s() ([]netip.Addr, error) {
	if _, ok := os.LookupEnv(upCandidateEnv); ok {
		return controlCandidateIPv4sWith(nil, systemControlInterfaceAddresses)
	}
	return controlCandidateIPv4sWith(tailscaleIPv4(), systemControlInterfaceAddresses)
}

func controlCandidateIPv4sWith(tailscale []netip.Addr, enumerate controlInterfaceEnumerator) ([]netip.Addr, error) {
	if injected, ok := os.LookupEnv(upCandidateEnv); ok {
		var candidates []netip.Addr
		for _, raw := range strings.Split(injected, ",") {
			if strings.TrimSpace(raw) == "" {
				continue
			}
			ip, err := netip.ParseAddr(strings.TrimSpace(raw))
			if err != nil || !ip.Is4() {
				return nil, fmt.Errorf("%s must be comma-separated IPv4 addresses", upCandidateEnv)
			}
			if allowedControlIPv4(ip) && !slices.Contains(candidates, ip) {
				candidates = append(candidates, ip)
			}
		}
		if len(candidates) == 0 {
			return nil, fmt.Errorf("%s contains no Tailscale or RFC1918 IPv4 address", upCandidateEnv)
		}
		return candidates, nil
	}

	interfaces, err := enumerate()
	if err != nil {
		return nil, err
	}
	candidates := append([]netip.Addr(nil), tailscale...)
	for _, iface := range interfaces {
		if isVirtualBridgeInterface(iface.name) {
			continue
		}
		for _, raw := range iface.addresses {
			prefix, err := netip.ParsePrefix(raw)
			if err != nil {
				return nil, err
			}
			ip := prefix.Addr()
			if ip.Is4() && ip.IsPrivate() && !slices.Contains(candidates, ip) {
				candidates = append(candidates, ip)
			}
		}
	}
	if len(candidates) == 0 {
		return nil, errors.New("no Tailscale or RFC1918 IPv4 address found; connect to a private network or set " + upCandidateEnv)
	}
	return candidates, nil
}

func systemControlInterfaceAddresses() ([]controlInterfaceAddresses, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var result []controlInterfaceAddresses
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 || isVirtualBridgeInterface(iface.Name) {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			return nil, err
		}
		current := controlInterfaceAddresses{name: iface.Name}
		for _, addr := range addrs {
			current.addresses = append(current.addresses, addr.String())
		}
		result = append(result, current)
	}
	return result, nil
}

func isVirtualBridgeInterface(name string) bool {
	for _, prefix := range virtualBridgeInterfacePrefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

func tailscaleIPv4() []netip.Addr {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "tailscale", "ip", "-4").Output()
	if err != nil {
		return nil
	}
	var candidates []netip.Addr
	for _, raw := range strings.Fields(string(out)) {
		ip, err := netip.ParseAddr(raw)
		if err == nil && ip.Is4() && isTailscaleIPv4(ip) && !slices.Contains(candidates, ip) {
			candidates = append(candidates, ip)
		}
	}
	return candidates
}

func allowedControlIPv4(ip netip.Addr) bool {
	return ip.Is4() && (ip.IsPrivate() || isTailscaleIPv4(ip))
}

func isTailscaleIPv4(ip netip.Addr) bool {
	return netip.MustParsePrefix("100.64.0.0/10").Contains(ip)
}

func readControlListenFile(path string) (controlListenFile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return controlListenFile{}, err
	}
	var out controlListenFile
	if err := json.Unmarshal(data, &out); err != nil {
		return controlListenFile{}, err
	}
	if len(out.Listen) == 0 || len(out.Listen) != len(out.Addrs) {
		return controlListenFile{}, errors.New("listen.json must contain matching listen and addrs lists")
	}
	return out, nil
}

func resolvedTokenPath(configPath, tokenPath string) string {
	if !filepath.IsAbs(tokenPath) {
		tokenPath = filepath.Join(filepath.Dir(configPath), tokenPath)
	}
	return tokenPath
}
