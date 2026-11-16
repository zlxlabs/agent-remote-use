package node

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/zlxlabs/agent-remote-use/internal/tlspin"
	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// join 生产默认值：collect 轮询间隔 2 秒（网关 /v1/pair/* 限速 60 次/分钟/IP，
// 只轮询 collect 的单台设备远低于上限）；本地等待截止 35 分钟——网关批准截止
// 默认 30 分钟，超期后 collect 返回 PAIRING_REJECTED，本地截止只兜网关无响应
// 的底。两者都可注入，测试不靠真实时长。
const (
	joinDefaultPollInterval = 2 * time.Second
	joinDefaultPollDeadline = 35 * time.Minute
	joinHTTPTimeout         = 15 * time.Second
)

// JoinOptions 的字段来自解码后的邀请串与命令行；Secret 只在内存里参与
// redeem 请求，不写盘、不进日志。SessionKey 留给测试注入，为空时用
// crypto/rand 生成 32 字节（256 bit ≥ 契约要求的 128 bit）。
type JoinOptions struct {
	Addrs        []string
	Pin          string
	PairingID    string
	Secret       string
	SessionKey   string
	DeviceName   string
	Platform     string
	Offered      []string
	DataDir      string
	PollInterval time.Duration
	PollDeadline time.Duration
	Out          io.Writer
	// DesktopBin 是本机 agent-desktop 的绝对路径（cmd 层用 FindDesktopBin
	// 定位）；与 Offered 里的 desktop 必须同在：申报 desktop 而写不出
	// desktop_bin 会让节点无适配器可挂，反之则白白挂适配器。
	DesktopBin string
	// NoService 跳过常驻服务安装，只打印手工命令（M1 行为）。
	NoService bool
	// InstallService 是服务安装的注入点（测试用），签名同
	// InstallNodeService；nil 时 Join 直接调 InstallNodeService。安装失败时
	// node.json 已写盘，Join 把它连同错误一起上抛（result 非空）。
	InstallService func(ServiceInstallOptions) (*ServiceInstallResult, error)
}

type JoinResult struct {
	Gateway    string
	GatewayPin string
	Device     string
	ConfigPath string
	TokenPath  string
}

// Join 走 M1 配对契约的设备端流程：自检（redeem 前完成，不消耗 TTL）→
// 按 addrs 顺序以 pin 尝试 redeem，首个 pin 握手成功的地址为准 → 轮询
// collect 至 approved/拒绝/截止 → 写 node.json + node.token → 默认安装并
// 启动常驻服务（--no-service 跳过，改打手工命令，即 M1 行为）。不自动重试：
// 每个地址至多一次 redeem，网关已给出结构化错误时直接失败。
func Join(opts JoinOptions) (*JoinResult, error) {
	if len(opts.Addrs) == 0 || opts.Pin == "" || opts.PairingID == "" || opts.Secret == "" ||
		opts.DeviceName == "" || opts.DataDir == "" || len(opts.Offered) == 0 {
		return nil, fmt.Errorf("join requires addrs, pin, pairing_id, secret, device_name, data_dir and offered")
	}
	// desktop 申报与 desktop_bin 必须同起同落（见 JoinOptions.DesktopBin）。
	if slices.Contains(opts.Offered, lease.ResourceDesktop) != (opts.DesktopBin != "") {
		return nil, fmt.Errorf("join requires offered desktop to agree with desktop_bin: offered=%v desktop_bin=%q", opts.Offered, opts.DesktopBin)
	}
	if opts.Platform == "" {
		opts.Platform = runtime.GOOS
	}
	interval := opts.PollInterval
	if interval <= 0 {
		interval = joinDefaultPollInterval
	}
	deadlineDur := opts.PollDeadline
	if deadlineDur <= 0 {
		deadlineDur = joinDefaultPollDeadline
	}
	// 自检先于兑换（设计要点 5）：版本一致性由 DecodeInvite 在读入时与本机
	// aru 比对完成，这里补数据目录可写。
	if err := checkDataDirWritable(opts.DataDir); err != nil {
		return nil, err
	}
	sessionKey := opts.SessionKey
	if sessionKey == "" {
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			return nil, err
		}
		sessionKey = hex.EncodeToString(b)
	}
	addr, err := redeemAcrossAddrs(opts, sessionKey)
	if err != nil {
		return nil, err
	}
	joinPrintf(opts.Out, "兑换成功（经 %s）。等待控制端批准……\n", addr)
	device, token, err := collectLoop(opts, addr, sessionKey, interval, deadlineDur)
	if err != nil {
		return nil, err
	}
	cfg := NodeConfigFile{Gateway: addr, GatewayPin: opts.Pin, Device: device, Resources: opts.Offered, DesktopBin: opts.DesktopBin}
	if err := WriteNodeConfig(opts.DataDir, cfg, token); err != nil {
		return nil, err
	}
	configPath := filepath.Join(opts.DataDir, NodeConfigFilename)
	result := &JoinResult{Gateway: addr, GatewayPin: opts.Pin, Device: device, ConfigPath: configPath, TokenPath: cfg.TokenFile}
	if opts.NoService {
		joinPrintf(opts.Out, "aru node run --config %s\n", configPath)
		return result, nil
	}
	// 默认装常驻服务：定义只含 aru/node/run/--config 与数据目录日志路径，
	// 不含令牌、网关地址、pin。失败时配置已落盘，连同手工命令一起上抛。
	exe, err := os.Executable()
	if err != nil {
		return result, fmt.Errorf("node config written to %s, but resolving the aru executable for service install failed: %w", configPath, err)
	}
	install := opts.InstallService
	if install == nil {
		install = InstallNodeService
	}
	res, installErr := install(ServiceInstallOptions{ArUPath: exe, ConfigPath: configPath, DataDir: opts.DataDir})
	if installErr != nil {
		return result, fmt.Errorf("node config written to %s, but installing the service failed: %w (run manually: aru node run --config %s)", configPath, installErr, configPath)
	}
	switch res.Status {
	case ServiceUnchanged:
		joinPrintf(opts.Out, "常驻服务定义未变化，保持现有服务：%s\n", res.DefinitionPath)
	default:
		joinPrintf(opts.Out, "常驻服务已安装并启动：%s\n节点日志：%s\n", res.DefinitionPath, filepath.Join(opts.DataDir, "logs", "node.out.log"))
	}
	return result, nil
}

// FindDesktopBin 在 aru 可执行文件同目录找 agent-desktop（Windows 是
// agent-desktop.exe）：安装脚本把两者放进同一目录。找到返回绝对路径；找不到
// 返回空串——desktop 不是必需资源，不报错。
func FindDesktopBin(exePath string) string {
	name := "agent-desktop"
	if runtime.GOOS == "windows" {
		name = "agent-desktop.exe"
	}
	path := filepath.Join(filepath.Dir(exePath), name)
	if fi, err := os.Stat(path); err == nil && !fi.IsDir() {
		return path
	}
	return ""
}

// checkDataDirWritable 是 join 的最小自检之一：目录可建、可写。探针文件写完
// 即删，不落内容。版本一致性自检由 cmd 侧 DecodeInvite 完成。
func checkDataDirWritable(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	probe := filepath.Join(dir, ".aru-join-probe")
	if err := os.WriteFile(probe, nil, 0o600); err != nil {
		return err
	}
	return os.Remove(probe)
}

// redeemAcrossAddrs 按候选地址顺序 redeem。换下一地址只发生在请求未送达
// 正确网关时：pin 不匹配（对端不是我们的网关）或传输层失败（未连上）。
// 网关已回结构化错误（如 PAIRING_REJECTED）时结果已定，fail fast。
// 全部地址耗尽时返回最后一个错误（全为 pin 不匹配时即 GATEWAY_PIN_MISMATCH）。
func redeemAcrossAddrs(opts JoinOptions, sessionKey string) (string, error) {
	var lastErr error
	for _, addr := range opts.Addrs {
		hc, err := tlspin.PinnedHTTPClient(addr, opts.Pin, joinHTTPTimeout)
		if err != nil {
			lastErr = err
			continue
		}
		body, err := postPairJSON(hc, addr, "/v1/pair/redeem", map[string]any{
			"pairing_id":        opts.PairingID,
			"secret":            opts.Secret,
			"session_key":       sessionKey,
			"device_name":       opts.DeviceName,
			"platform":          opts.Platform,
			"offered_resources": opts.Offered,
		})
		if err == nil {
			var out struct {
				State string `json:"state"`
			}
			if err := json.Unmarshal(body, &out); err != nil || out.State != "pending" {
				return "", fmt.Errorf("unexpected redeem response from %s: %s", addr, body)
			}
			return addr, nil
		}
		lastErr = err
		if !nextAddr(err) {
			return "", err
		}
	}
	if lastErr == nil {
		lastErr = errors.New("no candidate gateway addresses")
	}
	return "", lastErr
}

// nextAddr 报告 redeem 失败后是否换下一候选地址。
func nextAddr(err error) bool {
	if proto.Is(err, proto.GATEWAY_PIN_MISMATCH) {
		return true
	}
	var pe *proto.Error
	return !errors.As(err, &pe)
}

// collectLoop 轮询 collect 至 approved / 拒绝 / 本地截止。间隔与截止可注入。
func collectLoop(opts JoinOptions, addr, sessionKey string, interval, deadlineDur time.Duration) (device, token string, err error) {
	hc, err := tlspin.PinnedHTTPClient(addr, opts.Pin, joinHTTPTimeout)
	if err != nil {
		return "", "", err
	}
	deadline := time.Now().Add(deadlineDur)
	for {
		body, err := postPairJSON(hc, addr, "/v1/pair/collect", map[string]any{
			"pairing_id":  opts.PairingID,
			"session_key": sessionKey,
		})
		if err != nil {
			return "", "", err
		}
		var out struct {
			State     string `json:"state"`
			Device    string `json:"device"`
			NodeToken string `json:"node_token"`
		}
		if err := json.Unmarshal(body, &out); err != nil {
			return "", "", fmt.Errorf("unexpected collect response: %s", body)
		}
		switch out.State {
		case "approved":
			if out.Device == "" || out.NodeToken == "" {
				return "", "", fmt.Errorf("collect response missing device or node_token: %s", body)
			}
			return out.Device, out.NodeToken, nil
		case "pending":
		default:
			return "", "", fmt.Errorf("unexpected collect state %q", out.State)
		}
		if time.Now().Add(interval).After(deadline) {
			return "", "", fmt.Errorf("timed out waiting for approval of pairing %s", opts.PairingID)
		}
		time.Sleep(interval)
	}
}

// postPairJSON 发配对端点请求；非 200 时按网关错误体（{"error":CODE,...}）
// 还原 proto 错误，还原不出就报 INTERNAL 带状态码。
func postPairJSON(hc *http.Client, addr, path string, payload any) ([]byte, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(http.MethodPost, strings.TrimSuffix(addr, "/")+path, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, proto.MaxWSMessage))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		var pe proto.Error
		if json.Unmarshal(body, &pe) == nil && pe.Code != "" {
			return nil, &pe
		}
		return nil, proto.NewError(proto.INTERNAL, fmt.Sprintf("gateway http %d: %s", resp.StatusCode, body))
	}
	return body, nil
}

func joinPrintf(w io.Writer, format string, a ...any) {
	if w == nil {
		return
	}
	fmt.Fprintf(w, format, a...)
}
