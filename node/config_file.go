package node

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

// NodeConfigFile 是 `aru join` 写出、`aru node run --config` 消费的设备配置
// （M1 契约 §5）。节点令牌本体不在本文件，而在 TokenFile 指向的独立文件
// （0600）；Resources 是 join 兑换时上报的资源，--config 模式按它启用适配器。
// DesktopBin 是 join 在 aru 同目录找到的 agent-desktop 绝对路径（omitempty：
// 无 desktop 时与 M1 配置字节兼容），--config 模式据此启用 desktop 适配器。
type NodeConfigFile struct {
	Gateway    string   `json:"gateway"`
	GatewayPin string   `json:"gateway_pin"`
	Device     string   `json:"device"`
	TokenFile  string   `json:"token_file"`
	Resources  []string `json:"resources,omitempty"`
	DesktopBin string   `json:"desktop_bin,omitempty"`
}

const (
	NodeConfigFilename = "node.json"
	NodeTokenFilename  = "node.token"
)

// WriteNodeConfig 把令牌写进 TokenFile、配置写进 <dir>/node.json；目录 0700、
// 两个文件 0600。令牌经 tokenProtector 保护后落盘：Windows 是 dpapi1: +
// base64 密文（当前用户 DPAPI），其他平台明文（与 M1/M2 字节兼容）。
// TokenFile 为空时按 <dir>/node.token 填充绝对路径。
func WriteNodeConfig(dir string, cfg NodeConfigFile, token string) error {
	if cfg.Gateway == "" || cfg.GatewayPin == "" || cfg.Device == "" {
		return fmt.Errorf("node config requires gateway, gateway_pin and device")
	}
	if token == "" {
		return fmt.Errorf("node config requires a token")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// MkdirAll 对已存在目录不改权限；显式 Chmod 才能无条件保住契约的 0700。
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	tokenPath := cfg.TokenFile
	if tokenPath == "" {
		tokenPath = filepath.Join(dir, NodeTokenFilename)
	}
	absToken, err := filepath.Abs(tokenPath)
	if err != nil {
		return err
	}
	blob, err := tokenProtector.Encrypt(token)
	if err != nil {
		return err
	}
	if err := os.WriteFile(absToken, []byte(blob), 0o600); err != nil {
		return err
	}
	if err := os.Chmod(absToken, 0o600); err != nil {
		return err
	}
	cfg.TokenFile = absToken
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	cfgPath := filepath.Join(dir, NodeConfigFilename)
	if err := os.WriteFile(cfgPath, raw, 0o600); err != nil {
		return err
	}
	return os.Chmod(cfgPath, 0o600)
}

// ReadNodeConfig 读 node.json 并校验四个必填字段。
func ReadNodeConfig(path string) (*NodeConfigFile, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg NodeConfigFile
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("node config %s is not valid json: %v", path, err)
	}
	if cfg.Gateway == "" || cfg.GatewayPin == "" || cfg.Device == "" || cfg.TokenFile == "" {
		return nil, fmt.Errorf("node config %s requires gateway, gateway_pin, device and token_file", path)
	}
	return &cfg, nil
}

// ReadNodeToken 读配置指向的令牌文件（join 写出，0600）并按前缀解密：
// dpapi1: 密文解不开直接报错，无前缀旧明文照常返回。
func ReadNodeToken(cfg *NodeConfigFile) (string, error) {
	raw, err := os.ReadFile(cfg.TokenFile)
	if err != nil {
		return "", err
	}
	tok, err := decodeNodeTokenBlob(tokenProtector, raw)
	if err != nil {
		return "", fmt.Errorf("node token file %s: %v", cfg.TokenFile, err)
	}
	if tok == "" {
		return "", fmt.Errorf("node token file %s is empty", cfg.TokenFile)
	}
	return tok, nil
}

// NodeRunFlags 是 `aru node run` 的显式标志值；Set 记录哪些标志真的出现在
// 命令行上（flag.FlagSet.Visit）。env 不进来：--config 存在时 env 不参与冲突
// 判定，配置优先于 env。
type NodeRunFlags struct {
	Gateway    string
	GatewayPin string
	Device     string
	Token      string
	DesktopBin string
	Set        map[string]bool
}

// MergeNodeConfig 把 --config 与显式标志合并成生效值：显式标志与配置同在时
// 必须值相等，否则报错（不静默覆盖）；标志缺失时用配置值；配置缺 TokenFile
// 时 token 返回空串，由调用方走原有必填校验。desktop-bin 例外：配置缺
// desktop_bin（M1 旧配置）时显式标志放行不冲突——旧配置不阻止手动指定。
func MergeNodeConfig(cfg *NodeConfigFile, flags NodeRunFlags) (gateway, pin, device, token, desktopBin string, err error) {
	gateway, pin, device = cfg.Gateway, cfg.GatewayPin, cfg.Device
	desktopBin = cfg.DesktopBin
	if cfg.TokenFile != "" {
		token, err = ReadNodeToken(cfg)
		if err != nil {
			return "", "", "", "", "", err
		}
	}
	conflict := func(flag, given, want string) error {
		return fmt.Errorf("--%s %q conflicts with --config value %q; pass only one, or make them equal", flag, given, want)
	}
	if flags.Set["gateway"] && flags.Gateway != cfg.Gateway {
		return "", "", "", "", "", conflict("gateway", flags.Gateway, cfg.Gateway)
	}
	if flags.Set["gateway-pin"] && flags.GatewayPin != cfg.GatewayPin {
		return "", "", "", "", "", conflict("gateway-pin", flags.GatewayPin, cfg.GatewayPin)
	}
	if flags.Set["device"] && flags.Device != cfg.Device {
		return "", "", "", "", "", conflict("device", flags.Device, cfg.Device)
	}
	if token != "" && flags.Set["token"] && flags.Token != token {
		return "", "", "", "", "", conflict("token", flags.Token, token)
	}
	if flags.Set["desktop-bin"] && flags.DesktopBin != "" {
		if cfg.DesktopBin != "" && flags.DesktopBin != cfg.DesktopBin {
			return "", "", "", "", "", conflict("desktop-bin", flags.DesktopBin, cfg.DesktopBin)
		}
		desktopBin = flags.DesktopBin
	}
	return gateway, pin, device, token, desktopBin, nil
}

// ResolveNodeDataDir 根据 --config、--data-dir 解析节点数据目录。配置文件存在时，
// 数据目录固定为配置文件所在的绝对路径目录；显式数据目录必须与之相同。无配置时
// 原样返回显式数据目录，保持不使用 --config 的既有行为。
func ResolveNodeDataDir(configPath, flagDataDir string, flagSet bool) (string, error) {
	if configPath == "" {
		if flagSet {
			return flagDataDir, nil
		}
		return "", nil
	}
	absConfigPath, err := filepath.Abs(configPath)
	if err != nil {
		return "", err
	}
	configDir := filepath.Dir(absConfigPath)
	if !flagSet {
		return configDir, nil
	}
	absFlagDataDir, err := filepath.Abs(flagDataDir)
	if err != nil {
		return "", err
	}
	if absFlagDataDir != configDir {
		return "", fmt.Errorf("node-data-dir-mismatch: --data-dir path %q does not match --config directory %q", absFlagDataDir, configDir)
	}
	return configDir, nil
}

// DefaultNodeDataDir 返回设备端节点数据目录缺省值：macOS
// ~/Library/Application Support/aru/node，Windows %LOCALAPPDATA%\aru\node，
// 其余平台 ${XDG_DATA_HOME:-~/.local/share}/aru/node。
func DefaultNodeDataDir() (string, error) {
	switch runtime.GOOS {
	case "darwin":
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, "Library", "Application Support", "aru", "node"), nil
	case "windows":
		base := os.Getenv("LOCALAPPDATA")
		if base == "" {
			return "", fmt.Errorf("LOCALAPPDATA is not set; pass --data-dir to aru join")
		}
		return filepath.Join(base, "aru", "node"), nil
	default:
		base := os.Getenv("XDG_DATA_HOME")
		if base == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return "", err
			}
			base = filepath.Join(home, ".local", "share")
		}
		return filepath.Join(base, "aru", "node"), nil
	}
}
