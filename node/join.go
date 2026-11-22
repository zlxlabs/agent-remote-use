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

	"github.com/zlxlabs/agent-remote-use/adapter/agentdevice"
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
	// AllowExec 是设备端对 exec 适配器的显式同意，写进 node.json。
	AllowExec bool
	// EnvPath 是显式 --env-path 值；EnvPathSet 区分未传与显式空值。
	EnvPath    string
	EnvPathSet bool
	// NoService 跳过常驻服务安装，只打印手工命令（M1 行为）。
	NoService bool
	// WaitPermissions 是装完服务后等待桌面授权就绪的截止时长，仅 darwin
	// 且申报 desktop 时生效：nil 取默认 10 分钟（joinDefaultWaitPermissions），
	// 0 关闭等待，正值注入测试。命令行标志的接线由后续卡完成。截止后提示
	// aru node doctor 并正常返回——配对与服务已成功，授权等待不是失败。
	WaitPermissions *time.Duration
	// InstallService 是服务安装的注入点（测试用），签名同
	// InstallNodeService；nil 时 Join 直接调 InstallNodeService。安装失败时
	// node.json 已写盘，Join 把它连同错误一起上抛（result 非空）。
	InstallService func(ServiceInstallOptions) (*ServiceInstallResult, error)
	// Runner 是 Windows join 前置核验与 StopAndLock 的 schtasks 出口；
	// nil 用 os/exec。仅 windows 流程读。
	Runner CommandRunner
	// LockAcquire 限时取得 <dataDir>/node.lock 并保持，返回 release。签名与
	// leave 的 ServiceUninstallOptions.LockAcquire 相同。J1 即时探针取得后
	// 立即 release；J4/J5 的 StopAndLock 持到 WriteNodeConfig 之后。nil 时
	// windows join fail loud。cmd/aru 注入 acquireNodeLockWait。
	LockAcquire func(dataDir string, deadline time.Time) (release func() error, err error)
	// SystemDir 是 windows 任务动作 conhost 的系统目录绝对路径来源（空时
	// Join 用缺省 C:\Windows\System32）；仅 windows 安装流程读。
	SystemDir string
	// SelfCheckDeps 覆盖兑换前平台自检的外部依赖（测试注入点）；nil 按
	// 真实运行时构造（GOOS/GOARCH 取 runtime，会话走 currentSessionState）。
	SelfCheckDeps *joinSelfCheckDeps
}

type JoinResult struct {
	Gateway    string
	GatewayPin string
	Device     string
	ConfigPath string
	TokenPath  string
}

// Join 走 M1 配对契约的设备端流程：自检（redeem 前完成，不消耗 TTL）→
// Windows 还在 redeem 前做 Inspect/.leaving/锁探针（J1，零 HTTP）→
// 按 addrs 顺序 redeem → 轮询 collect → Windows 重查并持锁换代凭据
// → 释锁后安装常驻服务（--no-service 改打手工命令）。不自动重试：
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
	existingPath := ""
	existingTokenFile := ""
	if opts.EnvPathSet && opts.Platform != "windows" {
		// R2-F4:显式 --env-path 是恢复意图，旧 config 损坏不得阻断；非 Windows
		// 保持 Base 行为（直接用显式值覆盖），Windows 仍严格读取旧路由。
	} else {
		raw, readErr := os.ReadFile(filepath.Join(opts.DataDir, NodeConfigFilename))
		if readErr != nil && !os.IsNotExist(readErr) {
			return nil, readErr
		}
		if readErr == nil {
			var existing struct {
				Path      string `json:"path"`
				TokenFile string `json:"token_file"`
			}
			if err := json.Unmarshal(raw, &existing); err != nil {
				return nil, fmt.Errorf("existing node config is not valid json: %v", err)
			}
			existingTokenFile = existing.TokenFile
			if !opts.EnvPathSet {
				existingPath = existing.Path
			}
		}
	}
	envPath, envPathSource, err := resolveNodeEnvPath(opts.Platform, opts.EnvPath, opts.EnvPathSet, existingPath, os.Getenv("PATH"))
	if err != nil {
		return nil, err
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
	// aru 比对完成，这里补平台会话/架构检查与数据目录可写。
	sc := joinSelfCheckDeps{goos: runtime.GOOS, platform: opts.Platform, goarch: runtime.GOARCH}
	if opts.SelfCheckDeps != nil {
		sc = *opts.SelfCheckDeps
		sc.platform = opts.Platform
	}
	sc.noService = opts.NoService
	if err := runJoinSelfChecks(sc, opts.Out); err != nil {
		return nil, err
	}
	if err := checkDataDirWritable(opts.DataDir); err != nil {
		return nil, err
	}
	agentConfig, err := agentdevice.LoadConfig(opts.DataDir)
	if err != nil {
		return nil, fmt.Errorf("join-preflight-failed: agentdevice config: %w", err)
	}
	if agentConfig != nil {
		if err := ApplyNodeConfigPath(&NodeConfigFile{Path: envPath}); err != nil {
			return nil, err
		}
		adapter, err := agentdevice.New(*agentConfig, opts.DataDir)
		if err != nil {
			return nil, fmt.Errorf("join-preflight-failed: agentdevice bin %q: %w", agentConfig.Bin, err)
		}
		if err := adapter.Start(); err != nil {
			return nil, fmt.Errorf("join-preflight-failed: agentdevice bin %q: %w", agentConfig.Bin, err)
		}
	}
	if envPath == "" {
		joinPrintf(opts.Out, "未记录节点子进程 PATH（%s 继承登录环境）\n", opts.Platform)
	} else {
		joinPrintf(opts.Out, "记录节点子进程 PATH（来源：%s）：%s\n", envPathSource, envPath)
	}
	configPath := filepath.Join(opts.DataDir, NodeConfigFilename)
	if opts.Platform == "windows" {
		if err := joinWindowsGuard(opts, configPath, existingTokenFile, false); err != nil {
			return nil, err
		}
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
	cfg := NodeConfigFile{
		Gateway: addr, GatewayPin: opts.Pin, Device: device, Resources: opts.Offered,
		DesktopBin: opts.DesktopBin, AllowExec: opts.AllowExec, Path: envPath,
	}
	var result *JoinResult
	if opts.Platform == "windows" {
		result, err = joinWindowsCommit(opts, configPath, existingTokenFile, cfg, token)
		if err != nil {
			return result, err
		}
	} else {
		if err := WriteNodeConfig(opts.DataDir, cfg, token); err != nil {
			return nil, err
		}
		result = &JoinResult{Gateway: addr, GatewayPin: opts.Pin, Device: device, ConfigPath: configPath, TokenPath: cfg.TokenFile}
	}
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
	res, installErr := install(ServiceInstallOptions{ArUPath: exe, ConfigPath: configPath, DataDir: opts.DataDir, SystemDir: opts.SystemDir, Restart: true})
	if installErr != nil {
		return result, fmt.Errorf("node config written to %s, but installing the service failed: %w (run manually: aru node run --config %s)", configPath, installErr, configPath)
	}
	switch res.Status {
	case ServiceUnchanged:
		joinPrintf(opts.Out, "常驻服务定义未变化，已重启以加载新配置：%s\n", res.DefinitionPath)
	default:
		joinPrintf(opts.Out, "常驻服务已安装并启动：%s\n节点日志：%s\n", res.DefinitionPath, filepath.Join(opts.DataDir, "logs", "node.out.log"))
	}
	// 装完服务后只读节点写的 permissions.json 展示授权进度（设计要点 6：
	// 引导在节点，join 只展示）。--no-service 下没有自动启动的节点在写
	// 该文件，不等待。
	waitDesktopPermissions(permissionWaitDeps{
		out:      opts.Out,
		dataDir:  opts.DataDir,
		goos:     runtime.GOOS,
		desktop:  slices.Contains(opts.Offered, lease.ResourceDesktop),
		nosvc:    opts.NoService,
		wait:     opts.WaitPermissions,
		interval: interval,
	})
	return result, nil
}

func joinPairingConsumed(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("join-pairing-consumed: 配对已消费，处理后需要新邀请: %w", err)
}

func joinLeavingPath(dataDir, tokenFile string) string {
	if tokenFile == "" {
		tokenFile = filepath.Join(dataDir, NodeTokenFilename)
	}
	return tokenFile + NodeTokenLeavingSuffix
}

func checkJoinLeavingFile(dataDir, tokenFile string) error {
	path := joinLeavingPath(dataDir, tokenFile)
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("join refused: leftover token seal %s (finish leave or remove it)", path)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("stat %s: %w", path, err)
	}
	return nil
}

func probeWindowsNodeLock(lockAcquire func(dataDir string, deadline time.Time) (func() error, error), dataDir string) error {
	if lockAcquire == nil {
		return errors.New("windows join requires a node.lock acquire to prove no manual node is running")
	}
	release, err := lockAcquire(dataDir, time.Now())
	if err != nil {
		return fmt.Errorf("node-admission-denied: %w", err)
	}
	if err := release(); err != nil {
		return fmt.Errorf("node.lock probe release: %w", err)
	}
	return nil
}

func joinWindowsGuard(opts JoinOptions, configPath, tokenFile string, pairingConsumed bool) error {
	if _, err := ResolveWindowsInstallIdentity(configPath); err != nil {
		if pairingConsumed {
			return joinPairingConsumed(err)
		}
		return err
	}
	wrap := func(err error) error {
		if err == nil {
			return nil
		}
		if pairingConsumed {
			return joinPairingConsumed(err)
		}
		return err
	}
	if opts.LockAcquire == nil {
		return wrap(errors.New("windows join requires a node.lock acquire"))
	}
	owns, err := InspectWindowsInstall(opts.Runner, opts.DataDir, configPath)
	if err != nil {
		return wrap(err)
	}
	if err := checkJoinLeavingFile(opts.DataDir, tokenFile); err != nil {
		return wrap(err)
	}
	if opts.NoService && owns.Exists {
		return wrap(fmt.Errorf("windows join --no-service refused: scheduled task %s is installed; leave first or omit --no-service", owns.TaskName))
	}
	if !owns.Exists {
		if err := probeWindowsNodeLock(opts.LockAcquire, opts.DataDir); err != nil {
			return wrap(err)
		}
	}
	return nil
}

func joinWindowsCommit(opts JoinOptions, configPath, existingTokenFile string, cfg NodeConfigFile, token string) (*JoinResult, error) {
	if err := joinWindowsGuard(opts, configPath, existingTokenFile, true); err != nil {
		return nil, err
	}
	var release func() error
	if opts.NoService {
		var err error
		release, err = opts.LockAcquire(opts.DataDir, time.Now().Add(joinStopDeadline))
		if err != nil {
			return nil, joinPairingConsumed(fmt.Errorf("node-still-running: %w", err))
		}
	} else {
		var err error
		_, release, err = StopAndLockWindowsNode(opts.Runner, configPath, opts.DataDir, opts.LockAcquire, 0)
		if err != nil {
			return nil, joinPairingConsumed(err)
		}
	}
	finishConsumed := func(err error) error {
		return errors.Join(joinPairingConsumed(err), release())
	}
	if err := checkJoinLeavingFile(opts.DataDir, existingTokenFile); err != nil {
		return nil, finishConsumed(err)
	}
	if existingTokenFile != "" {
		if err := os.Remove(existingTokenFile); err != nil && !os.IsNotExist(err) {
			return nil, finishConsumed(fmt.Errorf("remove old node token %s: %w", existingTokenFile, err))
		}
	}
	if err := os.Remove(configPath); err != nil && !os.IsNotExist(err) {
		return nil, finishConsumed(fmt.Errorf("remove old node config %s: %w", configPath, err))
	}
	if err := WriteNodeConfig(opts.DataDir, cfg, token); err != nil {
		return nil, finishConsumed(err)
	}
	result := &JoinResult{
		Gateway: cfg.Gateway, GatewayPin: cfg.GatewayPin, Device: cfg.Device,
		ConfigPath: configPath, TokenPath: cfg.TokenFile,
	}
	if err := release(); err != nil {
		return result, fmt.Errorf("node.lock release failed after writing %s: %w", configPath, err)
	}
	return result, nil
}

// permissionWaitDeps 是授权进度等待的全部外部依赖；now/sleep/read 可注入，
// 测试不靠真实时长。
type permissionWaitDeps struct {
	out      io.Writer
	dataDir  string
	goos     string
	desktop  bool
	nosvc    bool
	wait     *time.Duration
	interval time.Duration
	now      func() time.Time
	sleep    func(time.Duration)
	read     func(path string) ([]byte, error)
}

// waitDesktopPermissions 读取 <data-dir>/permissions.json 逐项显示授权进度：
// 状态变化才重印；全部就绪即返回；截止后提示 aru node doctor 并正常返回。
// 读取失败（文件存在但损坏）时说明状态不可信，打印原因后不再等待。
func waitDesktopPermissions(d permissionWaitDeps) {
	if d.out == nil || d.goos != "darwin" || !d.desktop || d.nosvc {
		return
	}
	wait := joinDefaultWaitPermissions
	if d.wait != nil {
		if *d.wait <= 0 {
			return
		}
		wait = *d.wait
	}
	interval := d.interval
	if interval <= 0 {
		interval = joinDefaultPollInterval
	}
	now, sleep, read := d.now, d.sleep, d.read
	if now == nil {
		now = time.Now
	}
	if sleep == nil {
		sleep = time.Sleep
	}
	if read == nil {
		read = os.ReadFile
	}
	deadline := now().Add(wait)
	path := filepath.Join(d.dataDir, permissionStateFilename)
	joinPrintf(d.out, "等待桌面授权（最长 %s；就绪后自动继续）……\n", wait)
	printed := ""
	for {
		raw, err := read(path)
		if err != nil && !os.IsNotExist(err) {
			joinPrintf(d.out, "读取 %s 失败：%v；不再等待，可稍后运行 aru node doctor 查看授权状态。\n", path, err)
			return
		}
		if raw != nil {
			var f permissionFile
			if err := json.Unmarshal(raw, &f); err != nil {
				joinPrintf(d.out, "解析 %s 失败：%v；不再等待，可稍后运行 aru node doctor 查看授权状态。\n", path, err)
				return
			}
			if f.Error != "" {
				joinPrintf(d.out, "桌面授权检测失败：%s；不再等待，可稍后运行 aru node doctor 查看授权状态。\n", f.Error)
				if !f.Ready {
					joinPrintf(d.out, "%s。\n", PermissionDeniedHint)
				}
				return
			}
			if render := renderPermissionProgress(f); render != printed {
				fmt.Fprint(d.out, render)
				printed = render
			}
			if f.Ready {
				joinPrintf(d.out, "桌面授权已全部就绪。\n")
				return
			}
		}
		if now().Add(interval).After(deadline) {
			joinPrintf(d.out, "桌面授权等待截止（%s）。配对与服务已完成，节点在授权未就绪时也照常运行；可稍后运行 aru node doctor 查看授权状态。\n", wait)
			return
		}
		sleep(interval)
	}
}

// renderPermissionProgress 把状态文件渲染成逐项进度文本：必授权项标
// 已授权/待授权，automation 只展示，缺项按 unknown（与 fail closed 一致）。
// 有必授权项待授权且 grant_target 非空（#237）时追加一行告知授权对象——
// agent-desktop 是子进程，TCC 归属 aru 本体；就绪或旧文件（空 target）不打印。
func renderPermissionProgress(f permissionFile) string {
	var b strings.Builder
	b.WriteString("桌面授权进度：\n")
	for _, item := range permissionRequiredItems {
		b.WriteString("  " + item + ": " + permissionDisplay(f.Items[item]) + "\n")
	}
	var others []string
	for item := range f.Items {
		if !slices.Contains(permissionRequiredItems, item) {
			others = append(others, item)
		}
	}
	slices.Sort(others)
	for _, item := range others {
		state := f.Items[item]
		if state == "" {
			state = "unknown"
		}
		b.WriteString("  " + item + ": " + state)
		if item == "automation" {
			b.WriteString("（仅展示，不阻塞）")
		}
		b.WriteString("\n")
	}
	if !permissionReady(f.Items) {
		if f.GrantTarget != "" {
			b.WriteString("请在「系统设置 → 隐私与安全性」的对应列表中授权 " + f.GrantTarget +
				"（这是正在运行的 aru 本体，不是 agent-desktop）；如果列表里没有 aru，请点「＋」添加此路径\n")
		}
		b.WriteString(PermissionDeniedHint + "。\n")
	}
	return b.String()
}

// permissionDisplay 把必授权项的 state 翻成面向用户的注记；未知值与缺字段
// 一样显示「未知」（state 原文保留在括号外）。
func permissionDisplay(state string) string {
	if state == "" {
		state = "unknown"
	}
	note := "未知"
	switch state {
	case "granted":
		note = "已授权"
	case "denied":
		note = "待授权"
	}
	return state + "（" + note + "）"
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
