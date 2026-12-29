package hostsvc

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// windows 停旧截止：/End 后父退出经节点任务模式传导，锁等待给足余量；
// 测试经注入的 waitLock 直接控制结果，不依赖真实时长。
const WindowsTaskStopDeadline = 30 * time.Second

// WindowsTaskQueryMissing 只把两个有真实 absent 证据的 HRESULT 归为缺席；
// runner 错误经 %w 包装后由 errors.As 取真实退出码，绝不检查错误文案或 argv。
func WindowsTaskQueryMissing(taskName string, err error) (bool, error) {
	if err == nil {
		return false, nil
	}
	var exitCoder interface{ ExitCode() int }
	if errors.As(err, &exitCoder) {
		switch uint32(exitCoder.ExitCode()) {
		case 0x80070002, 0x80070003:
			return true, nil
		}
	}
	return false, fmt.Errorf("task-query-failed: query scheduled task %s: %w", taskName, err)
}

// QueryWindowsTaskDefinition 读系统侧任务 XML：rc0 且 XML 有效才算在册；
// 精确 absent 返回 (nil, nil)，其他查询/编码/XML 错误 fail loud。
func QueryWindowsTaskDefinition(runner CommandRunner, taskName string) ([]byte, error) {
	out, err := runner.Run("schtasks", "/Query", "/TN", taskName, "/XML", "/HRESULT")
	missing, qerr := WindowsTaskQueryMissing(taskName, err)
	if qerr != nil {
		return nil, qerr
	}
	if missing {
		return nil, nil
	}
	if err := validateWindowsTaskXML(out); err != nil {
		return nil, fmt.Errorf("task-query-failed: scheduled task %s returned invalid XML: %w", taskName, err)
	}
	return out, nil
}

// LegacyWindowsNodeTaskPresent 报告旧版固定任务名是否在册（旧安装的 join
// 用固定名 aru-node 注册，动作经 cmd /c 重定向，退出无法证明——#303 根因）。
// 查询故障上抛不当不在册，调用方必须在副作用前先问它（PR1 只 fail loud）。
func LegacyWindowsNodeTaskPresent(runner CommandRunner) (bool, error) {
	if runner == nil {
		runner = ExecCommandRunner{}
	}
	definition, err := QueryWindowsTaskDefinition(runner, NodeServiceName)
	if err != nil {
		return false, err
	}
	return definition != nil, nil
}

// ErrLegacyWindowsNode 是 PR1 遇到旧版安装时的 fail-loud 哨兵错误：
// 各入口（join/leave/install/uninstall/locator）用 errors.Is 判别并拒绝
// 产生任何副作用（PR1 不迁移，PR2 开放安全迁移）。
var ErrLegacyWindowsNode = errors.New("legacy-node-install-detected: scheduled task " + NodeServiceName +
	" was installed by an older aru and its node cannot be stopped or proven exited by this build" +
	"; remove that install manually (schtasks /End + /Delete, then remove its data dir), then re-run")

// WindowsTaskOwnership 是派生任务的在册状态与归属核验结论。
type WindowsTaskOwnership struct {
	// TaskName 是本次身份核验实际查询的派生任务名，供安装、卸载、join 与 doctor 复用。
	TaskName string
	// Exists 表示派生任务在系统侧在册。
	Exists bool
	// Definition 是在册时的任务 XML 原始字节（schtasks /Query /XML /HRESULT 输出）。
	Definition []byte
}

// VerifyWindowsTaskOwnership 查询 configPath 派生任务并核对动作 --config
// 归属：不在册返回 Exists=false；在册且归属本安装返回 Exists=true；在册但
// 定义坏或指向其他安装时返回错误——调用方不得对带错误的结果产生副作用
// （不 /F 覆盖、不 /End、不 /Delete）。仅两个有真实证据的 absent HRESULT
// 返回 Exists=false，其他查询故障 fail loud；退出证明仍由锁负责。
func (s NodeServices) VerifyWindowsTaskOwnership(runner CommandRunner, configPath string) (*WindowsTaskOwnership, error) {
	if runner == nil {
		runner = ExecCommandRunner{}
	}
	canon, err := s.ResolveWindowsInstallIdentity(configPath)
	if err != nil {
		return nil, err
	}
	taskName, err := WindowsNodeTaskName(canon)
	if err != nil {
		return nil, err
	}
	def, err := QueryWindowsTaskDefinition(runner, taskName)
	if err != nil {
		return nil, err
	}
	if def == nil {
		return &WindowsTaskOwnership{TaskName: taskName}, nil
	}
	got, err := ParseWindowsTaskConfigPath(def)
	if err != nil {
		return nil, fmt.Errorf("scheduled task %s has an unreadable definition: %w", taskName, err)
	}
	if _, err := s.RequireWindowsIdentityFixedPoint(got); err != nil {
		return nil, fmt.Errorf("scheduled task %s: %w", taskName, err)
	}
	gotName, err := WindowsNodeTaskName(got)
	if err != nil {
		return nil, fmt.Errorf("scheduled task %s has an invalid config path %q: %w", taskName, got, err)
	}
	if gotName != taskName {
		return nil, fmt.Errorf("scheduled task %s points at another install (config %q, want %q); refusing to touch it", taskName, got, configPath)
	}
	return &WindowsTaskOwnership{TaskName: taskName, Exists: true, Definition: def}, nil
}

// WindowsNodeTaskActive checks status only after proving task ownership.
func (s NodeServices) WindowsNodeTaskActive(runner CommandRunner, configPath string) (bool, error) {
	ownership, err := s.VerifyWindowsTaskOwnership(runner, configPath)
	if err != nil || !ownership.Exists {
		return false, err
	}
	out, err := runner.Run("powershell", "-NoProfile", "-NonInteractive", "-Command",
		"(Get-ScheduledTask -TaskName '"+ownership.TaskName+"').State")
	if err != nil {
		return false, fmt.Errorf("doctor-task-state-query: %w", err)
	}
	switch state := strings.TrimSpace(string(out)); state {
	case "Ready", "Running":
		return true, nil
	case "Disabled":
		return false, nil
	default:
		return false, fmt.Errorf("doctor-task-state-query: unknown state %q", state)
	}
}

// CheckWindowsTaskDefinitionAliases 在任务/本地文件副作用前拒绝数据目录中其他派生任务名的
// 本地 XML 副本；副本可能是旧路径拼写或部分安装的残留，错误同时给出文件与其
// XML 记录的 config 路径，不写入新的身份状态。
func (s NodeServices) CheckWindowsTaskDefinitionAliases(dataDir, configPath string) error {
	if dataDir == "" || !filepath.IsAbs(dataDir) {
		return fmt.Errorf("windows task alias check requires an absolute data directory, got %q", dataDir)
	}
	canon, err := s.ResolveWindowsInstallIdentity(configPath)
	if err != nil {
		return err
	}
	taskName, err := WindowsNodeTaskName(canon)
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		return fmt.Errorf("read Windows node data directory %s: %w", dataDir, err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, "aru-node-") || !strings.HasSuffix(name, ".task.xml") ||
			name == taskName+".task.xml" {
			continue
		}
		path := filepath.Join(dataDir, name)
		definition, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read aliased scheduled task definition %s: %w", path, err)
		}
		recordedConfig, parseErr := ParseWindowsTaskConfigPath(definition)
		if parseErr != nil {
			return fmt.Errorf("aliased scheduled task definition %s has an unreadable recorded config path: %w", path, parseErr)
		}
		return fmt.Errorf("aliased scheduled task definition %s records config %s; refusing to touch it", path, recordedConfig)
	}
	return nil
}

// InspectWindowsInstall 是 Windows leave/uninstall/join 共用的只读核验：旧固定名、
// 别名副本、派生任务归属。不读 .leaving（leave 当中断重跑凭据，join 在调用方
// 拒绝残留封存）。查询故障与他安装归属 fail loud，无副作用。
func (s NodeServices) InspectWindowsInstall(runner CommandRunner, dataDir, configPath string) (*WindowsTaskOwnership, error) {
	if runner == nil {
		runner = ExecCommandRunner{}
	}
	legacy, err := LegacyWindowsNodeTaskPresent(runner)
	if err != nil {
		return nil, err
	}
	if legacy {
		return nil, ErrLegacyWindowsNode
	}
	if err := s.CheckWindowsTaskDefinitionAliases(dataDir, configPath); err != nil {
		return nil, err
	}
	return s.VerifyWindowsTaskOwnership(runner, configPath)
}

// WindowsPublishState 报告一次 Windows 定义发布在系统侧与启动语义上的事实，
// 供调用方决定要不要 /Run 以及如何在 /Create 已生效但 sidecar 失败时补偿。
type WindowsPublishState struct {
	// TaskName 是本次发布核验的派生任务名（/End、/Run 的目标）。
	TaskName string
	// Created 表示 /Create 已在系统侧生效；sidecar 提交失败时它仍为 true。
	Created bool
	// Launch 表示按本次调用语义需要启动：首装/替换恒为 true，unchanged 时
	// 取 Restart。
	Launch bool
}

// WindowsEndTask 结束在册的 Windows 计划任务；runner 为 nil 用 os/exec。
// 消费者：StopAndLockWindowsNode（leave/卸载/join 共用）与 join 的二次 /End。
func WindowsEndTask(runner CommandRunner, taskName string) ([]byte, error) {
	if runner == nil {
		runner = ExecCommandRunner{}
	}
	out, err := runner.Run("schtasks", "/End", "/TN", taskName)
	if err != nil {
		return out, fmt.Errorf("stop scheduled task %s: %w", taskName, err)
	}
	return out, nil
}

// RunWindowsNodeTask 显式启动已发布的 Windows 计划任务。发布与启动分离是
// join 换代的核心约束：定义必须在写新凭据之前发布，锁释放之后才启动。
func RunWindowsNodeTask(runner CommandRunner, taskName string) error {
	if runner == nil {
		runner = ExecCommandRunner{}
	}
	if _, err := runner.Run("schtasks", "/Run", "/TN", taskName); err != nil {
		return fmt.Errorf("start scheduled task %s: %w", taskName, err)
	}
	return nil
}

// installNodeServiceWindows 装当前用户登录计划任务并启动（任务名按 config
// 路径派生，#303）：发布定义后显式 /Run。调用方保证旧节点已停（不持节点锁）；
// 本函数不 /End——停旧与退出证明是 join 的前置责任。
func (s NodeServices) installNodeServiceWindows(opts ServiceInstallOptions) (*ServiceInstallResult, error) {
	// 公开安装入口自行查询归属：它没有 join 的字节 0 窗口，也没有锁内快照。
	res, state, err := s.PublishWindowsNodeTask(opts, true, nil)
	if err != nil {
		return nil, err
	}
	if state.Launch {
		if err := RunWindowsNodeTask(opts.runner(), state.TaskName); err != nil {
			return nil, err
		}
	}
	return res, nil
}

// PublishWindowsNodeTask 发布 Windows 任务定义，从不 /Run：固定名旧任务在册 →
// legacy fail loud（不覆盖不停他安装）；归属核验通过后才写定义——派生任务
// 不在册用 /Create（无 /F：首装不得覆盖任何同名任务，竞态由 schtasks 自身
// 报错兑住）；在册且归属本安装才 /F 覆盖自己的任务。
//
// allowUnchanged 决定定义与系统动作语义一致时能否走 unchanged 快速路径：
// 公开 InstallNodeService 的重启语义需要它；join 换代传 false，必须显式
// /Create（否则旧动作的注册可能被当成「定义没变」而跳过覆盖）。
//
// locked 是调用方在字节 0 内已经取到的归属结论（join 传 StopAndLock 的
// requery，公开安装传 nil）。非 nil 时本函数不再查询旧固定名/别名/归属：
// 覆盖决定（/F）与调用方的二次 /End 必须基于同一个在册结果（R4-2）。快照与
// config 派生身份不一致、或在册却没有定义字节时 fail loud。
func (s NodeServices) PublishWindowsNodeTask(opts ServiceInstallOptions, allowUnchanged bool, locked *WindowsTaskOwnership) (*ServiceInstallResult, WindowsPublishState, error) {
	var state WindowsPublishState
	canonArU, err := s.ResolveWindowsInstallIdentity(opts.ArUPath)
	if err != nil {
		return nil, state, err
	}
	canonCfg, err := s.ResolveWindowsInstallIdentity(opts.ConfigPath)
	if err != nil {
		return nil, state, err
	}
	opts.ArUPath, opts.ConfigPath = canonArU, canonCfg
	if opts.User == "" {
		account, err := s.windowsAccount()
		if err != nil {
			return nil, state, fmt.Errorf("windows service install requires the current account: %w", err)
		}
		opts.User = account
	}
	if err := validateSpec("windows", opts.spec()); err != nil {
		return nil, state, err
	}
	if err := validateDataDirHost(opts.DataDir); err != nil {
		return nil, state, err
	}
	runner := opts.runner()
	var owns *WindowsTaskOwnership
	if locked != nil {
		derived, err := WindowsNodeTaskName(opts.ConfigPath)
		if err != nil {
			return nil, state, err
		}
		if locked.TaskName != "" && locked.TaskName != derived {
			return nil, state, fmt.Errorf("scheduled task snapshot mismatch: locked ownership is %q but config %s derives %q",
				locked.TaskName, opts.ConfigPath, derived)
		}
		if locked.Exists && len(locked.Definition) == 0 {
			return nil, state, fmt.Errorf("scheduled task snapshot for %s reports an installed task without a definition", derived)
		}
		owns = &WindowsTaskOwnership{TaskName: derived, Exists: locked.Exists, Definition: locked.Definition}
	} else {
		legacy, err := LegacyWindowsNodeTaskPresent(runner)
		if err != nil {
			return nil, state, err
		}
		if legacy {
			return nil, state, ErrLegacyWindowsNode
		}
		if err := s.CheckWindowsTaskDefinitionAliases(opts.DataDir, opts.ConfigPath); err != nil {
			return nil, state, err
		}
		verified, err := s.VerifyWindowsTaskOwnership(runner, opts.ConfigPath)
		if err != nil {
			return nil, state, err
		}
		owns = verified
	}
	taskName := owns.TaskName
	state.TaskName = taskName
	xmlPath := filepath.Join(opts.DataDir, taskName+".task.xml")
	def, err := WindowsTaskXML(opts.spec())
	if err != nil {
		return nil, state, err
	}
	if allowUnchanged {
		unchanged, _, err := serviceDefinitionState(xmlPath, def)
		if err != nil {
			return nil, state, err
		}
		if unchanged && owns.Exists {
			actual, err := ParseWindowsTaskAction(owns.Definition)
			if err != nil {
				return nil, state, fmt.Errorf("read registered scheduled task action: %w", err)
			}
			expected, err := ParseWindowsTaskAction(def)
			if err != nil {
				return nil, state, fmt.Errorf("read desired scheduled task action: %w", err)
			}
			equivalent, err := windowsTaskActionEquivalent(actual, expected)
			if err != nil {
				return nil, state, fmt.Errorf("compare scheduled task launch semantics: %w", err)
			}
			triggersSame, err := WindowsTaskTriggersEquivalent(owns.Definition, def)
			if err != nil {
				return nil, state, fmt.Errorf("compare scheduled task triggers: %w", err)
			}
			// 任务被禁用或缺 Settings/Enabled 时启动语义已变，必须 /Create /F
			// 收敛（R4-3）；缺 Triggers 在 triggersSame 里已经算「不同」。
			enabledSame, err := windowsTaskEnabledEquivalent(owns.Definition, def)
			if err != nil {
				return nil, state, fmt.Errorf("compare scheduled task enablement: %w", err)
			}
			if equivalent && triggersSame && enabledSame {
				state.Launch = opts.Restart
				return &ServiceInstallResult{DefinitionPath: xmlPath, Status: ServiceUnchanged}, state, nil
			}
		}
	}
	existed := owns.Exists
	if err := mkdirNodeLogs(opts.DataDir); err != nil {
		return nil, state, err
	}
	temp, err := os.CreateTemp(opts.DataDir, taskName+".task-*.xml")
	if err != nil {
		return nil, state, err
	}
	tempPath := temp.Name()
	if _, err := temp.Write(def); err != nil {
		closeErr := temp.Close()
		removeErr := os.Remove(tempPath)
		if closeErr != nil || removeErr != nil {
			return nil, state, fmt.Errorf("write temporary task definition: %w (close: %v, remove: %v)", err, closeErr, removeErr)
		}
		return nil, state, err
	}
	if err := temp.Close(); err != nil {
		if removeErr := os.Remove(tempPath); removeErr != nil {
			return nil, state, fmt.Errorf("close temporary task definition: %w (remove: %v)", err, removeErr)
		}
		return nil, state, err
	}
	createArgs := []string{"/Create"}
	if owns.Exists {
		// 归属核验已通过：只覆盖自己的派生任务。
		createArgs = append(createArgs, "/F")
	}
	createArgs = append(createArgs, "/TN", taskName, "/XML", tempPath)
	if _, err := runner.Run("schtasks", createArgs...); err != nil {
		if removeErr := os.Remove(tempPath); removeErr != nil {
			return nil, state, fmt.Errorf("create scheduled task: %w (remove temporary task definition: %v)", err, removeErr)
		}
		return nil, state, fmt.Errorf("create scheduled task: %w", err)
	}
	// /Create 已生效：即使后续 sidecar 提交失败，调用方（join）仍要按它补偿。
	state.Created = true
	if err := os.Rename(tempPath, xmlPath); err != nil {
		if removeErr := os.Remove(tempPath); removeErr != nil {
			return nil, state, fmt.Errorf("commit scheduled task definition: %w (remove temporary task definition: %v)", err, removeErr)
		}
		return nil, state, fmt.Errorf("commit scheduled task definition: %w", err)
	}
	state.Launch = true
	return installResult(xmlPath, existed), state, nil
}

// StopAndLockWindowsNode 在册才 /End，限时取锁并持有，锁内重查系统归属。
// 重查失败必须 release 后上抛。调用方只用返回的归属决定 /Delete，不得用
// 本地副本。join 换代与 leave 卸载共用此原语。
func (s NodeServices) StopAndLockWindowsNode(runner CommandRunner, configPath, dataDir string, lockAcquire func(dataDir string, deadline time.Time) (func() error, error), deadline time.Duration) (*WindowsTaskOwnership, func() error, error) {
	if configPath == "" {
		return nil, nil, errors.New("windows uninstall requires the node config path (derive the scheduled task name)")
	}
	if lockAcquire == nil {
		return nil, nil, errors.New("windows uninstall requires a node.lock acquire to prove the node exited")
	}
	if runner == nil {
		runner = ExecCommandRunner{}
	}
	owns, err := s.InspectWindowsInstall(runner, dataDir, configPath)
	if err != nil {
		return nil, nil, err
	}
	if owns.Exists {
		if _, err := WindowsEndTask(runner, owns.TaskName); err != nil {
			return nil, nil, err
		}
	}
	if deadline <= 0 {
		deadline = WindowsTaskStopDeadline
	}
	release, err := lockAcquire(dataDir, time.Now().Add(deadline))
	if err != nil {
		return nil, nil, fmt.Errorf("node-still-running: %w", err)
	}
	requery, err := s.VerifyWindowsTaskOwnership(runner, configPath)
	if err != nil {
		return nil, nil, errors.Join(err, release())
	}
	return requery, release, nil
}

// uninstallNodeServiceWindows 的停止证明分态：
//   - 派生任务在册 → 归属核验 → /End（/End 失败 fail loud）；
//   - 查询故障（非「不在册」）→ fail loud，任务与材料保留；
//   - 锁限时拿不到 → node-still-running fail loud（含同目录手工节点场景）；
//   - 拿到锁后重查系统归属：在册才 /Delete；副本无论是否存在都尝试删除。
//
// 删除顺序：持锁删派生任务与副本 → Cleanup（.leaving/config）→ release。
// 不删 node.lock。release 错误 errors.Join 上抛，不得 defer 丢掉。
func (s NodeServices) uninstallNodeServiceWindows(opts ServiceUninstallOptions, runner CommandRunner) error {
	owns, release, err := s.StopAndLockWindowsNode(runner, opts.ConfigPath, opts.DataDir, opts.LockAcquire, opts.StopDeadline)
	if err != nil {
		return err
	}
	finish := func(err error) error {
		return errors.Join(err, release())
	}
	xmlPath := filepath.Join(opts.DataDir, owns.TaskName+".task.xml")
	if owns.Exists {
		if _, err := runner.Run("schtasks", "/Delete", "/F", "/TN", owns.TaskName); err != nil {
			return finish(fmt.Errorf("delete scheduled task: %w", err))
		}
	}
	if err := os.Remove(xmlPath); err != nil && !os.IsNotExist(err) {
		return finish(err)
	}
	if opts.Cleanup != nil {
		if err := opts.Cleanup(); err != nil {
			return finish(err)
		}
	}
	return finish(nil)
}

// WindowsNodeTaskName derives the per-install task name from a canonical
// configuration path. Resolve the physical identity before calling it; the
// normalization here only handles separators and preserves case. The known
// vectors live in node/service_install_win_test.go.
func WindowsNodeTaskName(configPath string) (string, error) {
	normalized, err := NormalizeWindowsConfigPath(configPath)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(normalized))
	return "aru-node-" + hex.EncodeToString(sum[:8]), nil
}

// NormalizeWindowsConfigPath 验证绝对路径并收敛分隔符、重复分隔符、尾分隔符
// ，保留大小写。Windows 路径用纯字符串解析，使该派生算法可在 Linux CI 锁定。
func NormalizeWindowsConfigPath(p string) (string, error) {
	original := p
	p = strings.ReplaceAll(p, "/", `\`)
	if strings.HasPrefix(p, `\\?\`) || strings.HasPrefix(p, `\\.\`) {
		return "", fmt.Errorf("windows config path must not use an extended path prefix: %q", original)
	}
	unc := strings.HasPrefix(p, `\\`)
	driveLetter := len(p) > 0 && (p[0] >= 'A' && p[0] <= 'Z' || p[0] >= 'a' && p[0] <= 'z')
	drive := len(p) >= 3 && driveLetter && p[1] == ':' && p[2] == '\\'
	posixAbsolute := runtime.GOOS != "windows" && filepath.IsAbs(original)
	// Linux CI 模拟：已规范化的 `\tmp\...`（单前导反斜杠）再次进入时仍视为
	// 同一模拟身份，保证 Resolve→WindowsNodeTaskName 双重规范化幂等。
	simulatedNormalized := runtime.GOOS != "windows" && len(p) > 0 && p[0] == '\\' && !unc && !drive
	if !unc && !drive && !posixAbsolute && !simulatedNormalized {
		return "", fmt.Errorf("windows config path must be absolute: %q", original)
	}
	if (posixAbsolute || simulatedNormalized) && !unc && !drive {
		p = `\` + strings.TrimLeft(p, `\`)
	}
	body := p
	if drive {
		body = p[3:]
	} else if unc || posixAbsolute || simulatedNormalized {
		body = strings.TrimLeft(p, `\`)
	}
	parts := make([]string, 0)
	for _, segment := range strings.Split(body, `\`) {
		switch segment {
		case "":
			continue
		case ".", "..":
			return "", fmt.Errorf("windows config path must not contain %q segments: %q", segment, original)
		default:
			parts = append(parts, segment)
		}
	}
	if unc && len(parts) < 2 {
		return "", fmt.Errorf("UNC config path must include a server and share: %q", original)
	}
	joined := strings.Join(parts, `\`)
	if unc {
		return `\\` + joined, nil
	}
	if drive {
		return p[:2] + `\` + joined, nil
	}
	return `\` + joined, nil
}

// ResolveWindowsInstallIdentity 把任意拼写的安装路径解析为规范身份：已存在
// 的 config/exe/目录打开句柄取最终路径；config 不存在时规范化父目录并拼
// 基名。其他前缀、API 错误、无法确定身份一律 windows-install-identity-invalid
// fail loud，不回退原输入。非 Windows 无注入时走纯字符串规范化（行为不变）。
func (s NodeServices) ResolveWindowsInstallIdentity(p string) (string, error) {
	if s.ResolveWindowsPath != nil {
		canon, err := s.ResolveWindowsPath(p)
		if err != nil {
			return "", err
		}
		if _, err := NormalizeWindowsConfigPath(canon); err != nil {
			return "", fmt.Errorf("windows-install-identity-invalid: resolver returned a non-canonical path %q: %w", canon, err)
		}
		return canon, nil
	}
	return s.resolveWindowsIdentityOS(p)
}

// RequireWindowsIdentityFixedPoint 要求反解路径（任务 XML 里的 --config、
// ArUPath、Command）满足“原串 == 规范串”不动点；别名拼写不静默接受为另
// 一身份，一律 windows-install-identity-invalid fail loud。生产 Windows 严格
// 比较 raw 与 canonical；Linux 仅对 POSIX 宿主路径（filepath.IsAbs）保留
// 规范化后相等的模拟兼容（第二个消费者是 Linux 既有 POSIX fixture），
// Windows 风格拼写（盘符/UNC/反斜杠，含 C:/ 分隔符变体）在任何平台都走严格分支。
func (s NodeServices) RequireWindowsIdentityFixedPoint(raw string) (string, error) {
	canon, err := s.ResolveWindowsInstallIdentity(raw)
	if err != nil {
		return "", err
	}
	if canon == raw {
		return canon, nil
	}
	// Linux POSIX 模拟兼容：仅宿主绝对路径（如 /tmp/...）允许规范化后相等。
	// Windows 风格原串（含 C:/、重复分隔符、大小写差异、目录别名）不走该分支。
	if runtime.GOOS != "windows" && filepath.IsAbs(raw) {
		if normRaw, normErr := NormalizeWindowsConfigPath(raw); normErr == nil && normRaw == canon {
			return canon, nil
		}
	}
	return "", fmt.Errorf("windows-install-identity-invalid: aliased install path %q canonicalizes to %q; refusing to accept it as another spelling", raw, canon)
}

// stripWindowsFinalPrefix 剥句柄最终路径前缀：只接受 `\\?\C:\...` 与
// `\\?\UNC\server\share\...`；其他前缀（卷 GUID、设备路径等）一律拒绝。
func stripWindowsFinalPrefix(final string) (string, error) {
	const uncPrefix = `\\?\UNC\`
	const drivePrefix = `\\?\`
	if strings.HasPrefix(final, uncPrefix) {
		rest := strings.TrimPrefix(final, uncPrefix)
		if rest == "" {
			return "", fmt.Errorf("windows-install-identity-invalid: empty UNC final path %q", final)
		}
		return `\\` + rest, nil
	}
	if strings.HasPrefix(final, drivePrefix) {
		rest := strings.TrimPrefix(final, drivePrefix)
		if len(rest) < 3 || rest[1] != ':' || (rest[2] != '\\' && rest[2] != '/') {
			return "", fmt.Errorf("windows-install-identity-invalid: unsupported final path prefix %q", final)
		}
		return rest, nil
	}
	return "", fmt.Errorf("windows-install-identity-invalid: unsupported final path prefix %q", final)
}

// ResolveParentForMissing 是 config 不存在时的父目录回落：父必须存在且
// 自身可确定身份，拼回基名后整体再过一次纯字符串规范化（消除盘符根自带
// 尾分隔符导致的 C:\\node.json 双斜杠）并返回规范后的完整路径。
func (s NodeServices) ResolveParentForMissing(p string) (string, error) {
	dir := filepath.Dir(p)
	base := filepath.Base(p)
	if dir == "" || dir == "." || base == "" {
		return "", fmt.Errorf("windows-install-identity-invalid: cannot derive parent identity for %q", p)
	}
	parentCanon, err := s.ResolveWindowsInstallIdentity(dir)
	if err != nil {
		return "", err
	}
	joined := parentCanon + `\` + base
	norm, err := NormalizeWindowsConfigPath(joined)
	if err != nil {
		return "", fmt.Errorf("windows-install-identity-invalid: joined parent identity %q: %w", joined, err)
	}
	return norm, nil
}

func (s NodeServices) windowsAccount() (string, error) {
	if s.WindowsAccount != nil {
		return s.WindowsAccount()
	}
	u, err := user.Current()
	if err != nil {
		return "", err
	}
	return u.Username, nil
}

func (s NodeServices) installedWindowsConfigPath(loc ServiceLocator, defaultConfig func() (string, error)) (string, error) {
	runner := loc.runner()
	legacy, err := LegacyWindowsNodeTaskPresent(runner)
	if err != nil {
		return "", err
	}
	if legacy {
		return "", ErrLegacyWindowsNode
	}
	source := loc.WindowsConfigPath
	if source == "" {
		source, err = defaultConfig()
		if err != nil {
			return "", err
		}
	}
	canonSource, err := s.ResolveWindowsInstallIdentity(source)
	if err != nil {
		return "", err
	}
	taskName, err := WindowsNodeTaskName(canonSource)
	if err != nil {
		return "", err
	}
	defPath := "scheduled task " + taskName
	out, err := QueryWindowsTaskDefinition(runner, taskName)
	if err != nil {
		return "", err
	}
	if out == nil {
		return "", fmt.Errorf("%w: %s", ErrNodeServiceNotFound, defPath)
	}
	locatedConfig, err := ParseWindowsTaskConfigPath(out)
	if err != nil {
		return "", fmt.Errorf("node service definition %s: %w", defPath, err)
	}
	if _, err := s.RequireWindowsIdentityFixedPoint(locatedConfig); err != nil {
		return "", fmt.Errorf("node service definition %s: %w", defPath, err)
	}
	locatedTaskName, err := WindowsNodeTaskName(locatedConfig)
	if err != nil {
		return "", fmt.Errorf("node service definition %s has invalid config %q: %w", defPath, locatedConfig, err)
	}
	if locatedTaskName != taskName {
		return "", fmt.Errorf("node service definition %s points at config %q with a different derived task identity", defPath, locatedConfig)
	}
	return checkLocatedConfig(defPath, locatedConfig)
}
