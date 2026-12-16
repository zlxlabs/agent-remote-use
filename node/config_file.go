package node

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// NodeConfigFile 是 `aru join` 写出、`aru node run --config` 消费的设备配置
// （M1 契约 §5）。节点令牌本体不在本文件，而在 TokenFile 指向的独立文件
// （0600）；Resources 是 join 兑换时上报的资源，--config 模式按它启用适配器。
// DesktopBin 是 join 在 aru 同目录找到的 agent-desktop 绝对路径（omitempty：
// 无 desktop 时与 M1 配置字节兼容），--config 模式据此启用 desktop 适配器。
// AllowExec 是设备端对 exec 适配器的显式同意；旧配置缺少此键时零值为 false。
// AllowFS 与 FSRoots 是 fs 伴随资源的设备端同意与可选根目录限制（旧配置
// 缺少时零值为 false/空，空列表表示允许设备全部可达路径）。
type NodeConfigFile struct {
	Gateway    string   `json:"gateway"`
	GatewayPin string   `json:"gateway_pin"`
	Device     string   `json:"device"`
	TokenFile  string   `json:"token_file"`
	Resources  []string `json:"resources,omitempty"`
	DesktopBin string   `json:"desktop_bin,omitempty"`
	AllowExec  bool     `json:"allow_exec,omitempty"`
	AllowFS    bool     `json:"allow_fs,omitempty"`
	FSRoots    []string `json:"fs_roots,omitempty"`
	Path       string   `json:"path,omitempty"`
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
	cfg, err := writeNodeToken(dir, cfg, token)
	if err != nil {
		return err
	}
	return writeNodeConfigFile(dir, cfg)
}

// writeNodeToken 校验并写令牌。Join 在非 Windows 上于配置重读之前调用它，
// 使重读与 node.json 写入之间不再夹令牌落盘。
func writeNodeToken(dir string, cfg NodeConfigFile, token string) (NodeConfigFile, error) {
	if cfg.Path != "" {
		if err := validateNodeEnvPath(cfg.Path); err != nil {
			return NodeConfigFile{}, err
		}
	}
	if cfg.Gateway == "" || cfg.GatewayPin == "" || cfg.Device == "" {
		return NodeConfigFile{}, fmt.Errorf("node config requires gateway, gateway_pin and device")
	}
	if token == "" {
		return NodeConfigFile{}, fmt.Errorf("node config requires a token")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return NodeConfigFile{}, err
	}
	// MkdirAll 对已存在目录不改权限；显式 Chmod 才能无条件保住契约的 0700。
	if err := os.Chmod(dir, 0o700); err != nil {
		return NodeConfigFile{}, err
	}
	tokenPath := cfg.TokenFile
	if tokenPath == "" {
		tokenPath = filepath.Join(dir, NodeTokenFilename)
	}
	absToken, err := filepath.Abs(tokenPath)
	if err != nil {
		return NodeConfigFile{}, err
	}
	blob, err := tokenProtector.Encrypt(token)
	if err != nil {
		return NodeConfigFile{}, err
	}
	if err := os.WriteFile(absToken, []byte(blob), 0o600); err != nil {
		return NodeConfigFile{}, err
	}
	if err := os.Chmod(absToken, 0o600); err != nil {
		return NodeConfigFile{}, err
	}
	cfg.TokenFile = absToken
	return cfg, nil
}

func writeNodeConfigFile(dir string, cfg NodeConfigFile) error {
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
	if cfg.Path != "" {
		if err := validateNodeEnvPath(cfg.Path); err != nil {
			return nil, err
		}
	}
	return &cfg, nil
}

// readJoinConfig 在兑换前和发布时读取既有代次。node.json 由本流程与人工编辑共享，
// 没有共同的锁协议；本流程保证重读与写入相邻（其间只有内存操作），不承诺与
// 毫秒级同时保存互斥。Windows 换代在删除配置前读取，写入前只再确认路径仍不存在
// （出现则拒绝覆盖），因为发布任务无法与写入放进同一次内存操作。
// 曾经存在的配置和悬空软链都不是新装。
func readJoinConfig(path string, allowFS, recoverPath, required bool) (*NodeConfigFile, error) {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		_, statErr := os.Lstat(path)
		if os.IsNotExist(statErr) && !required {
			return nil, nil
		}
		if statErr != nil && !os.IsNotExist(statErr) {
			err = statErr
		}
	}
	if err == nil {
		var cfg *NodeConfigFile
		err = json.Unmarshal(raw, &cfg)
		if err == nil && cfg == nil {
			err = fmt.Errorf("expected a JSON object")
		}
		if err == nil {
			return cfg, nil
		}
	}
	if allowFS {
		return nil, fmt.Errorf("rejoin-fs-roots-unreadable: %s: %w", path, err)
	}
	if recoverPath {
		return nil, nil
	}
	return nil, fmt.Errorf("existing node config %s: %w", path, err)
}

// ApplyNodeConfigPath applies the persisted subprocess PATH from node.json. Join
// and node run share this function so adapter preflight sees the same environment
// as the installed node process.
func ApplyNodeConfigPath(cfg *NodeConfigFile) error {
	if cfg == nil || cfg.Path == "" {
		return nil
	}
	return os.Setenv("PATH", cfg.Path)
}

// validateNodeEnvPath checks the PATH contract shared by join and node run.
func validateNodeEnvPath(path string) error {
	if path == "" {
		return fmt.Errorf("node-env-path-invalid: path must not be empty")
	}
	for _, entry := range strings.Split(path, string(filepath.ListSeparator)) {
		if entry == "" {
			return fmt.Errorf("node-env-path-invalid: path contains an empty entry")
		}
		if !filepath.IsAbs(entry) {
			return fmt.Errorf("node-env-path-invalid: entry %q is not an absolute path", entry)
		}
	}
	return nil
}

// resolveNodeEnvPath selects and validates the PATH to persist during join.
// explicitSet distinguishes an omitted flag from an explicitly empty value.
func resolveNodeEnvPath(platform, explicit string, explicitSet bool, existing, caller string) (path, source string, err error) {
	switch {
	case explicitSet:
		path, source = explicit, "flag"
	case existing != "":
		path, source = existing, "existing"
	case platform == "darwin" || platform == "linux":
		path, source = caller, "caller"
	default:
		return "", "", nil
	}
	if err := validateNodeEnvPath(path); err != nil {
		return "", "", err
	}
	return path, source, nil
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
	AllowExec  bool
	AllowFS    bool
	FSRoots    []string
	Set        map[string]bool
}

// MergedNodeRun 是 --config 与显式标志合并后的节点生效配置；fs 两项与
// allow-exec 同语义（配置决定，显式标志必须同值，否则报冲突）。
type MergedNodeRun struct {
	Gateway    string
	Pin        string
	Device     string
	Token      string
	DesktopBin string
	AllowExec  bool
	AllowFS    bool
	FSRoots    []string
}

// MergeNodeConfig 把 --config 与显式标志合并成生效值：显式标志与配置同在时
// 必须值相等，否则报错（不静默覆盖）；标志缺失时用配置值；配置缺 TokenFile
// 时 token 返回空串，由调用方走原有必填校验。desktop-bin 例外：配置缺
// desktop_bin（M1 旧配置）时显式标志放行不冲突——旧配置不阻止手动指定；
// allow-exec/allow-fs/fs-root 由配置决定，显式标志与配置值不同时报冲突。
// fs-root 隐含 fs 能力：给了 --fs-root 而合并后未开 allow-fs 时报错。
func MergeNodeConfig(cfg *NodeConfigFile, flags NodeRunFlags) (MergedNodeRun, error) {
	out := MergedNodeRun{
		Gateway: cfg.Gateway, Pin: cfg.GatewayPin, Device: cfg.Device,
		DesktopBin: cfg.DesktopBin, AllowExec: cfg.AllowExec, AllowFS: cfg.AllowFS, FSRoots: cfg.FSRoots,
	}
	if cfg.TokenFile != "" {
		token, err := ReadNodeToken(cfg)
		if err != nil {
			return MergedNodeRun{}, err
		}
		out.Token = token
	}
	conflict := func(flag, given, want string) error {
		return fmt.Errorf("--%s %q conflicts with --config value %q; pass only one, or make them equal", flag, given, want)
	}
	if flags.Set["gateway"] && flags.Gateway != cfg.Gateway {
		return MergedNodeRun{}, conflict("gateway", flags.Gateway, cfg.Gateway)
	}
	if flags.Set["gateway-pin"] && flags.GatewayPin != cfg.GatewayPin {
		return MergedNodeRun{}, conflict("gateway-pin", flags.GatewayPin, cfg.GatewayPin)
	}
	if flags.Set["device"] && flags.Device != cfg.Device {
		return MergedNodeRun{}, conflict("device", flags.Device, cfg.Device)
	}
	if out.Token != "" && flags.Set["token"] && flags.Token != out.Token {
		return MergedNodeRun{}, conflict("token", flags.Token, out.Token)
	}
	if flags.Set["allow-exec"] && flags.AllowExec != cfg.AllowExec {
		return MergedNodeRun{}, conflict("allow-exec", fmt.Sprint(flags.AllowExec), fmt.Sprint(cfg.AllowExec))
	}
	if flags.Set["allow-fs"] && flags.AllowFS != cfg.AllowFS {
		return MergedNodeRun{}, conflict("allow-fs", fmt.Sprint(flags.AllowFS), fmt.Sprint(cfg.AllowFS))
	}
	if flags.Set["fs-root"] {
		if !out.AllowFS {
			return MergedNodeRun{}, fmt.Errorf("--fs-root requires --allow-fs (or allow_fs in the node config)")
		}
		if !slices.Equal(flags.FSRoots, cfg.FSRoots) {
			return MergedNodeRun{}, conflict("fs-root", strings.Join(flags.FSRoots, ","), strings.Join(cfg.FSRoots, ","))
		}
	}
	if flags.Set["desktop-bin"] && flags.DesktopBin != "" {
		if cfg.DesktopBin != "" && flags.DesktopBin != cfg.DesktopBin {
			return MergedNodeRun{}, conflict("desktop-bin", flags.DesktopBin, cfg.DesktopBin)
		}
		out.DesktopBin = flags.DesktopBin
	}
	return out, nil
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
