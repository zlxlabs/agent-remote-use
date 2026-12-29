package node

import (
	"bytes"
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
	"github.com/zlxlabs/agent-remote-use/adapter/fs"
	"github.com/zlxlabs/agent-remote-use/internal/hostsvc"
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
	// AllowFS 是设备端对 fs 伴随资源的显式同意；目录策略由人维护 fs.json。
	AllowFS bool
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
	// PublishWindowsTask is a test hook for publishing the next task definition.
	// Join always publishes with allowUnchanged=false and uses the ownership
	// established under the lock, without querying it again. The bool reports
	// whether /Create took effect, even if committing the sidecar failed.
	// When nil, join calls the host service publisher.
	PublishWindowsTask func(ServiceInstallOptions, *WindowsTaskOwnership) (*ServiceInstallResult, bool, error)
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

// hasLegacyFSRoots only examines top-level keys of an already parsed object.
func hasLegacyFSRoots(object map[string]json.RawMessage) bool {
	for key := range object {
		if strings.EqualFold(key, "fs_roots") {
			return true
		}
	}
	return false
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
	configPath := filepath.Join(opts.DataDir, NodeConfigFilename)
	if opts.Platform == "windows" {
		// R4-1：data-dir 只定到目录，config 文件本身还可能是跨目录别名（文件
		// 链接、大小写或短名拼写）。字节 1、字节 0、旧材料、发布定义与写配置
		// 必须共用解析后的同一身份；解析结果不得丢弃——否则锁停在别名目录，
		// 任务却指向真实目录，退出证明与凭据换代都会失效。
		//
		// 只有句柄最终路径（生产 Windows、注入 resolver 的测试）才是宿主可定位
		// 的绝对路径，此时它同时决定磁盘身份；非 Windows 且无 resolver 时
		// ResolveWindowsInstallIdentity 只做字符串归一（模拟身份，不是宿主
		// 路径），磁盘仍用原 data-dir，任务名仍由 WindowsNodeTaskName 归一，
		// 两者一致。
		canonicalConfig, resolveErr := ResolveWindowsNodeConfigIdentity(configPath)
		if resolveErr != nil {
			return nil, resolveErr
		}
		if filepath.IsAbs(canonicalConfig) {
			configPath = canonicalConfig
			opts.DataDir = windowsInstallDataDir(canonicalConfig)
		}
	}
	if opts.AllowFS {
		if _, err := fs.LoadConfig(opts.DataDir); err != nil {
			return nil, err
		}
	}
	existingPath := ""
	existingTokenFile := ""
	raw, err := os.ReadFile(configPath)
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("read existing node config: %w", err)
		}
		if _, statErr := os.Lstat(configPath); statErr == nil {
			return nil, fmt.Errorf("read existing node config: %w", err)
		} else if !os.IsNotExist(statErr) {
			return nil, statErr
		}
	} else {
		damaged := func() error {
			return fmt.Errorf("node-config-damaged: %s is not a valid node configuration; first write any required directory restrictions to %s, then move the damaged file away and rerun the same command", configPath, filepath.Join(opts.DataDir, fs.ConfigFile))
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		opening, err := dec.Token()
		if err != nil || opening != json.Delim('{') {
			return nil, damaged()
		}
		object := make(map[string]json.RawMessage)
		invalidFields := false
		for dec.More() {
			keyToken, err := dec.Token()
			if err != nil {
				return nil, damaged()
			}
			key, ok := keyToken.(string)
			if !ok {
				return nil, damaged()
			}
			var value json.RawMessage
			if err := dec.Decode(&value); err != nil {
				return nil, damaged()
			}
			object[key] = value
			switch {
			case strings.EqualFold(key, "path"):
				if err := json.Unmarshal(value, &existingPath); err != nil {
					invalidFields = true
				}
			case strings.EqualFold(key, "token_file"):
				if err := json.Unmarshal(value, &existingTokenFile); err != nil {
					invalidFields = true
				}
			}
		}
		if _, err := dec.Token(); err != nil {
			return nil, damaged()
		}
		var trailing any
		if err := dec.Decode(&trailing); err != io.EOF {
			return nil, damaged()
		}
		if hasLegacyFSRoots(object) {
			return nil, fmt.Errorf("fs-roots-legacy-location: move node.json fs_roots to %s before pairing", filepath.Join(opts.DataDir, fs.ConfigFile))
		}
		if invalidFields {
			return nil, damaged()
		}
		if opts.EnvPathSet {
			existingPath = ""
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
	if opts.Platform == "windows" {
		if err := joinWindowsGuard(opts, configPath, existingTokenFile, false); err != nil {
			return nil, err
		}
	}
	addr, device, token, sessionPath, err := joinPairing(opts, interval, deadlineDur)
	if err != nil {
		return nil, err
	}
	cfg := NodeConfigFile{
		Gateway: addr, GatewayPin: opts.Pin, Device: device, Resources: opts.Offered,
		DesktopBin: opts.DesktopBin, AllowExec: opts.AllowExec, AllowFS: opts.AllowFS, Path: envPath,
	}
	var result *JoinResult
	if opts.Platform == "windows" {
		// Windows 默认安装的整代发布（发布定义 → 二次 /End → 写凭据 → 释放
		// 字节 0 → 显式 /Run）全在 joinWindowsCommit 内完成。通用尾部「先写
		// config 再 install」正是 #303 的根因窗口（旧动作读新令牌），Windows
		// 不得再走那条路径。
		result, err = joinWindowsCommit(opts, configPath, existingTokenFile, cfg, token)
		if result != nil {
			if removeErr := os.Remove(sessionPath); removeErr != nil {
				err = errors.Join(err, fmt.Errorf("配置已写好但会话文件未删除: %w", removeErr))
			}
		}
		if err != nil {
			return result, err
		}
		if opts.NoService {
			joinPrintf(opts.Out, "aru node run --config %s\n", configPath)
		}
		return result, nil
	}
	if err := WriteNodeConfig(opts.DataDir, cfg, token); err != nil {
		return nil, err
	}
	result = &JoinResult{Gateway: addr, GatewayPin: opts.Pin, Device: device, ConfigPath: configPath, TokenPath: cfg.TokenFile}
	if err := os.Remove(sessionPath); err != nil {
		return result, fmt.Errorf("配置已写好但会话文件未删除: %w", err)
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
	installStartedAt := time.Now()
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
		out:       opts.Out,
		dataDir:   opts.DataDir,
		goos:      runtime.GOOS,
		desktop:   slices.Contains(opts.Offered, lease.ResourceDesktop),
		nosvc:     opts.NoService,
		wait:      opts.WaitPermissions,
		interval:  interval,
		startedAt: installStartedAt,
	})
	return result, nil
}

func joinPairingConsumed(err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("join-pairing-consumed: 配对已消费，会话已保留；处理后重新运行同一条命令可继续: %w", err)
}

// joinLeavingSeals 返回 join 必须检查的两处封存：新凭据的默认写入目的地
// <data-dir>/node.token.leaving 与旧 config 记录的 TokenFile 的 .leaving。
// 旧 config 没有 TokenFile 时只剩前者；两条路径可能重叠，去重后按固定顺序
// 检查。
func joinLeavingSeals(dataDir, tokenFile string) []string {
	destination := filepath.Join(dataDir, NodeTokenFilename) + NodeTokenLeavingSuffix
	seals := []string{destination}
	if tokenFile != "" && tokenFile+NodeTokenLeavingSuffix != destination {
		seals = append(seals, tokenFile+NodeTokenLeavingSuffix)
	}
	return seals
}

// checkJoinLeavingSeals 在兑换前、collect 后和写新凭据前检查两处封存。任一
// 存在即拒绝（leave 未完成）；Stat 的非 NotExist 错误同样 fail loud，不得当成
// 无封存。
func checkJoinLeavingSeals(dataDir, tokenFile string) error {
	for _, path := range joinLeavingSeals(dataDir, tokenFile) {
		if _, err := os.Stat(path); err == nil {
			return fmt.Errorf("join refused: leftover token seal %s (finish leave or remove it)", path)
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("stat %s: %w", path, err)
		}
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

// windowsInstallDataDir gets the parent of the canonical config using Windows
// separators even when a test drives the Windows flow on a Unix host.
func windowsInstallDataDir(configPath string) string {
	if i := strings.LastIndexByte(configPath, '\\'); i >= 0 {
		if i == 2 && configPath[1] == ':' {
			return configPath[:3]
		}
		return configPath[:i]
	}
	return filepath.Dir(configPath)
}

func joinWindowsGuard(opts JoinOptions, configPath, tokenFile string, pairingConsumed bool) error {
	if _, err := ResolveWindowsNodeConfigIdentity(configPath); err != nil {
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
	if err := checkJoinLeavingSeals(opts.DataDir, tokenFile); err != nil {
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

// joinWindowsCommit 在持字节 1 的 CLI 边界内完成 Windows 换代，顺序固定为：
// J3 重查（含两处封存）→ StopAndLock（必要时首次 /End、限时取字节 0、锁内
// 重查）→ 两处封存 → 删旧 token/config → 发布定义（/Create，仅锁内重查仍在
// 册才 /F，不 /Run）→ 原任务在册时二次 /End → WriteNodeConfig → 释放字节 0
// → 显式 /Run。
//
// 旧顺序（先写凭据再装定义）会让旧动作读到新 token（#303）；新顺序让定义先
// 指向新动作、二次 /End 杀掉覆盖前拉起的旧实例、凭据最后落地，release 之后
// 才启动。--no-service 不创建/结束/运行任务，只做锁内凭据换代。
func joinWindowsCommit(opts JoinOptions, configPath, existingTokenFile string, cfg NodeConfigFile, token string) (*JoinResult, error) {
	if err := joinWindowsGuard(opts, configPath, existingTokenFile, true); err != nil {
		return nil, err
	}
	var owns *WindowsTaskOwnership
	var release func() error
	if opts.NoService {
		var err error
		release, err = opts.LockAcquire(opts.DataDir, time.Now().Add(hostsvc.WindowsTaskStopDeadline))
		if err != nil {
			return nil, joinPairingConsumed(fmt.Errorf("node-still-running: %w", err))
		}
	} else {
		var err error
		owns, release, err = StopAndLockWindowsNode(opts.Runner, configPath, opts.DataDir, opts.LockAcquire, 0)
		if err != nil {
			return nil, joinPairingConsumed(err)
		}
	}
	finishConsumed := func(err error) error {
		return errors.Join(joinPairingConsumed(err), release())
	}
	// 持字节 0 后再查两处封存：J1/J3 到取锁之间可能有 leave 落下封存。
	if err := checkJoinLeavingSeals(opts.DataDir, existingTokenFile); err != nil {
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
	var published *ServiceInstallResult
	if !opts.NoService {
		var err error
		published, err = joinWindowsPublish(opts, configPath, owns, finishConsumed)
		if err != nil {
			return nil, err
		}
	}
	// 二次 /End 之后才写新凭据：发布到写配置之间被分钟触发器拉起的实例读到
	// 的只能是已经被删掉的旧 config。
	if err := WriteNodeConfig(opts.DataDir, cfg, token); err != nil {
		return nil, finishConsumed(err)
	}
	result := &JoinResult{
		Gateway: cfg.Gateway, GatewayPin: cfg.GatewayPin, Device: cfg.Device,
		ConfigPath: configPath, TokenPath: cfg.TokenFile,
	}
	// 字节 0 先释放：release 失败时新凭据已落盘（返回 result+错误），但不得
	// /Run——锁状态不明时启动节点可能被自己的旧锁拒绝或绕过退出证明。
	if err := release(); err != nil {
		return result, fmt.Errorf("node.lock release failed after writing %s: %w", configPath, err)
	}
	if opts.NoService {
		return result, nil
	}
	if err := hostsvc.RunWindowsNodeTask(opts.Runner, owns.TaskName); err != nil {
		return result, fmt.Errorf("node config written to %s, but starting scheduled task %s failed: %w (run manually: aru node run --config %s)",
			configPath, owns.TaskName, err, configPath)
	}
	joinPrintf(opts.Out, "常驻服务已定义并启动：%s\n节点日志：%s\n",
		published.DefinitionPath, filepath.Join(opts.DataDir, "logs", "node.out.log"))
	return result, nil
}

// joinWindowsPublish 在持字节 0 的窗口内发布新定义（不 /Run）：只有锁内重查
// 确认原任务在册才经 /F 覆盖自己的任务，首装无 /F。如果 /Create 已生效但
// sidecar 提交失败，原任务在册时仍必须尽力完成二次 /End，不得带旧实例静默
// 返回（两种错误用 errors.Join 保留）。
func joinWindowsPublish(opts JoinOptions, configPath string, owns *WindowsTaskOwnership, finishConsumed func(error) error) (*ServiceInstallResult, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, finishConsumed(fmt.Errorf("resolving the aru executable for scheduled task publication failed: %w", err))
	}
	publish := opts.PublishWindowsTask
	if publish == nil {
		publish = func(so ServiceInstallOptions, locked *WindowsTaskOwnership) (*ServiceInstallResult, bool, error) {
			res, state, err := hostServices().PublishWindowsNodeTask(so, false, locked)
			return res, state.Created, err
		}
	}
	// owns 是 StopAndLock 在字节 0 内取到的唯一在册结论：覆盖决定（/F）与
	// 下面的二次 /End 共用它，发布内部不再查询归属（R4-2）。
	built, created, pubErr := publish(ServiceInstallOptions{
		ArUPath: exe, ConfigPath: configPath, DataDir: opts.DataDir,
		SystemDir: opts.SystemDir, Runner: opts.Runner,
	}, owns)
	if pubErr != nil {
		if created && owns.Exists {
			if _, endErr := hostsvc.WindowsEndTask(opts.Runner, owns.TaskName); endErr != nil {
				return nil, finishConsumed(errors.Join(pubErr, endErr))
			}
		}
		return nil, finishConsumed(pubErr)
	}
	// 发布成功：原任务在册时再 /End 一次。二次 /End 能否杀掉 /Create /F 覆盖
	// 前拉起的旧定义实例仍待真机 P-END 证明（本卡只锁顺序）。
	if owns.Exists {
		if _, err := hostsvc.WindowsEndTask(opts.Runner, owns.TaskName); err != nil {
			return nil, finishConsumed(err)
		}
	}
	return built, nil
}

// permissionWaitDeps 是授权进度等待的全部外部依赖；now/sleep/read 可注入，
// 测试不靠真实时长。
type permissionWaitDeps struct {
	out       io.Writer
	dataDir   string
	goos      string
	desktop   bool
	nosvc     bool
	wait      *time.Duration
	interval  time.Duration
	startedAt time.Time
	now       func() time.Time
	sleep     func(time.Duration)
	read      func(path string) ([]byte, error)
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
			if !f.StartedAt.IsZero() && !f.StartedAt.Before(d.startedAt) {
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
			return "", "", fmt.Errorf("unexpected collect response: %w", err)
		}
		switch out.State {
		case "approved":
			if out.Device == "" || out.NodeToken == "" {
				return "", "", errors.New("collect response missing device or node_token")
			}
			return out.Device, out.NodeToken, nil
		case "pending":
		default:
			return "", "", errors.New("unexpected collect state")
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
		return nil, proto.NewError(proto.INTERNAL, fmt.Sprintf("gateway http %d", resp.StatusCode))
	}
	return body, nil
}

func joinPrintf(w io.Writer, format string, a ...any) {
	if w == nil {
		return
	}
	fmt.Fprintf(w, format, a...)
}
