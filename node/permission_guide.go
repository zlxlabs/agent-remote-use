package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
)

// Mac 授权观察（#144 M2c；#237 改为以 aru 本体为授权对象）：节点启动时检测
// agent-desktop 的 TCC 状态并持续写 <data-dir>/permissions.json；首次 hello_ok
// 后才至多一次发起 --request，只打开首个必要未授项，之后仅在真实观察到当前
// 项 granted 后推进下一页。判定只认
// `permissions` stdout JSON 的 data.<item>.state——某项就绪当且仅当
// state == "granted"，其余一律未就绪（fail closed）。请求标记按授权对象和
// 节点文件指纹持久化，避免同一程序反复弹窗。
const (
	permissionStateFilename          = "permissions.json"
	permissionGuidePollInterval      = 2 * time.Second
	permissionGuideReadyPollInterval = 30 * time.Second
	joinDefaultWaitPermissions       = 10 * time.Minute
)

const PermissionDeniedHint = "如果列表里已经有 aru 但开关是关着的，直接打开开关；macOS 不会再弹窗"

// permissionRequiredItems 必须全部 granted 才算就绪；automation 只展示不阻塞。
var permissionRequiredItems = []string{"accessibility", "screen_recording"}

var errPermissionObservation = errors.New("permission-observation-failed")
var errPermissionWrite = errors.New("permission-state-write-failed")

// permissionFile 是 permissions.json 的落盘形状：节点写，join 与 doctor 读。
type permissionFile struct {
	Items        map[string]string       `json:"items"`
	StartedAt    time.Time               `json:"started_at"`
	CheckedAt    time.Time               `json:"checked_at"`
	Requested    bool                    `json:"requested"`
	Guided       bool                    `json:"guided"`
	GrantTarget  string                  `json:"grant_target"`
	RequestedFor []permissionRequestMark `json:"requested_for,omitempty"`
	Ready        bool                    `json:"ready"`
	Error        string                  `json:"error,omitempty"`
}

type permissionRequestMark struct {
	GrantTarget string `json:"grant_target"`
	Fingerprint string `json:"fingerprint"`
}

// permissionGuideProgress is process-local guidance state. It is shared only by
// the handshake-triggered request and the existing observation loop; it is not
// persisted, so a restart never reopens a settings page automatically.
type permissionGuideProgress struct {
	observationMu  sync.Mutex
	active         bool
	item           string
	observing      bool
	observationErr error
	items          map[string]string
	stopped        bool
}

func (p *permissionGuideProgress) begin() {
	p.observationMu.Lock()
	defer p.observationMu.Unlock()
	p.observing = true
	p.observationErr = errors.New("permission observation not yet completed")
}

func (p *permissionGuideProgress) record(items map[string]string, err error) {
	if p == nil {
		return
	}
	p.observationMu.Lock()
	defer p.observationMu.Unlock()
	if p.observing && !p.stopped {
		p.items, p.observationErr = items, err
	}
}

func (p *permissionGuideProgress) stop(err error) {
	if p == nil {
		return
	}
	p.observationMu.Lock()
	defer p.observationMu.Unlock()
	if p.observing && !p.stopped {
		p.stopped = true
		p.observationErr = err
	}
}

// openSettingsBin 与 permissionSettingsURL 是 open 引导的固定形状（#237）：
// URL 键必须覆盖 permissionRequiredItems 的全部字面量（引导序列测试锁定）。
const openSettingsBin = "/usr/bin/open"

var permissionSettingsURL = map[string]string{
	"accessibility":    "x-apple.systempreferences:com.apple.preference.security?Privacy_Accessibility",
	"screen_recording": "x-apple.systempreferences:com.apple.preference.security?Privacy_ScreenCapture",
}

// parsePermissionStates 从 agent-desktop permissions 的 stdout 解析各项状态；
// stdout 不是合法 JSON 时返回 nil（调用方按失败处理），data 为空对象时返回
// 空 map（必授权项缺失即未就绪）。
func parsePermissionStates(stdout []byte) map[string]string {
	var raw struct {
		Data map[string]struct {
			State string `json:"state"`
		} `json:"data"`
	}
	if err := json.Unmarshal(stdout, &raw); err != nil {
		return nil
	}
	states := make(map[string]string, len(raw.Data))
	for k, v := range raw.Data {
		states[k] = v.State
	}
	return states
}

// permissionReady 报告必授权项是否全部 granted。
func permissionReady(states map[string]string) bool {
	for _, item := range permissionRequiredItems {
		if states[item] != "granted" {
			return false
		}
	}
	return true
}

// shouldRunPermissionGuide 判定本节点是否做授权引导：仅 darwin、配置了
// desktop_bin、数据目录可用且当前是 Aqua 会话（LaunchAgent 由图形会话拉起）。
// 会话探测失败按无法确认处理，不引导。goos 与 session 注入，linux CI 可测。
func shouldRunPermissionGuide(goos, desktopBin, dataDir string, session func() (sessionState, error)) bool {
	if goos != "darwin" || desktopBin == "" || dataDir == "" {
		return false
	}
	ss, err := session()
	return err == nil && ss.Interactive
}

type permissionGuideDeps struct {
	dataDir   string
	startedAt time.Time
	run       func(argv []string) ([]byte, int, error)
	// open 执行 open 设置页命令（argv[0] = openSettingsBin），executable 解析
	// 节点本体路径写入 grant_target；fingerprint 返回节点文件的 size+mtime。
	open        func(argv []string) (int, error)
	executable  func() (string, error)
	fingerprint func(string) (string, error)
	stateMu     *sync.Mutex
	progress    *permissionGuideProgress
	now         func() time.Time
	sleep       func(time.Duration)
	log         func(msg string)
}

// runPermissionGuide 持续观察；握手请求启动本进程的页面推进。
func runPermissionGuide(ctx context.Context, d permissionGuideDeps) {
	target, err := d.executable()
	if err != nil {
		if ctx.Err() == nil {
			d.progress.stop(fmt.Errorf("permission-guide-executable-unresolved: %w", err))
		}
		d.log(fmt.Sprintf("permission-guide-executable-unresolved err=%v; permission guide stopped", err))
		return
	}
	path := filepath.Join(d.dataDir, permissionStateFilename)
	for ctx.Err() == nil {
		lockGuideState(d.stateMu)
		previous, err := refreshPermissionState(d, path, target)
		if err != nil && !errors.Is(err, errPermissionObservation) && !errors.Is(err, errPermissionWrite) && ctx.Err() == nil {
			d.progress.stop(err)
		} else {
			d.progress.record(previous.Items, err)
		}
		if err == nil {
			advancePermissionGuide(d, previous)
		}
		unlockGuideState(d.stateMu)
		if err != nil {
			if !errors.Is(err, errPermissionObservation) && !errors.Is(err, errPermissionWrite) {
				d.log("permission-state-refresh-failed " + err.Error())
				return
			}
			d.log(err.Error())
		}
		interval := permissionGuidePollInterval
		if err == nil && previous.Ready {
			d.log("permission-ready")
			interval = permissionGuideReadyPollInterval
		}
		d.sleep(interval)
	}
}

func runPermissionRequest(ctx context.Context, d permissionGuideDeps) {
	target, err := d.executable()
	if err != nil {
		d.log(fmt.Sprintf("permission-guide-executable-unresolved err=%v; request skipped", err))
		return
	}
	fingerprint, err := d.fingerprint(target)
	if err != nil {
		d.log(fmt.Sprintf("permission-guide-fingerprint-failed err=%v; request skipped", err))
		return
	}
	path := filepath.Join(d.dataDir, permissionStateFilename)
	lockGuideState(d.stateMu)
	defer unlockGuideState(d.stateMu)
	previous, err := refreshPermissionState(d, path, target)
	d.progress.record(previous.Items, err)
	if err != nil {
		d.log("permission-state-refresh-failed " + err.Error())
		return
	}
	if previous.Ready {
		return
	}
	for _, mark := range previous.RequestedFor {
		if mark.GrantTarget == target && mark.Fingerprint == fingerprint {
			previous.Requested = true
			if err := writePermissionFile(path, previous); err != nil {
				d.log("permission-state-write-failed " + err.Error())
			}
			return
		}
	}
	previous.RequestedFor = append(previous.RequestedFor, permissionRequestMark{GrantTarget: target, Fingerprint: fingerprint})
	previous.Requested = true
	previous.Guided = true
	if err := writePermissionFile(path, previous); err != nil {
		d.log("permission-state-write-failed " + err.Error())
		return
	}
	reqOut, reqRC, reqErr := d.run([]string{"permissions", "--request"})
	d.log(fmt.Sprintf("permission-request rc=%d err=%v out=%dB", reqRC, reqErr, len(reqOut)))
	item := firstPendingPermission(previous.Items)
	if item == "" {
		return
	}
	if d.progress != nil {
		d.progress.active = true
		d.progress.item = item
	}
	openPermissionSettings(d, item)
}

// firstPendingPermission returns the first required item not confirmed granted.
func firstPendingPermission(states map[string]string) string {
	for _, item := range permissionRequiredItems {
		if states[item] != "granted" {
			return item
		}
	}
	return ""
}

// advancePermissionGuide opens a later settings page only after the currently
// guided item is observed granted. Caller holds stateMu to serialize state and
// settings-page actions with the handshake request.
func advancePermissionGuide(d permissionGuideDeps, observed permissionFile) {
	if d.progress == nil || !d.progress.active || observed.Items[d.progress.item] != "granted" {
		return
	}
	next := nextPendingPermission(observed.Items, d.progress.item)
	if next == "" {
		d.progress.active = false
		d.progress.item = ""
		return
	}
	d.progress.item = next
	openPermissionSettings(d, next)
}

func openPermissionSettings(d permissionGuideDeps, item string) {
	openRC, openErr := d.open([]string{openSettingsBin, permissionSettingsURL[item]})
	d.log(fmt.Sprintf("permission-settings-open item=%s rc=%d err=%v", item, openRC, openErr))
}

// nextPendingPermission scans only after the current item. Earlier items may
// have been skipped or revoked, but a settings page is never reopened backward.
func nextPendingPermission(states map[string]string, current string) string {
	for i, item := range permissionRequiredItems {
		if item != current {
			continue
		}
		for _, next := range permissionRequiredItems[i+1:] {
			if states[next] != "granted" {
				return next
			}
		}
		return ""
	}
	return ""
}

func refreshPermissionState(d permissionGuideDeps, path, target string) (permissionFile, error) {
	var f permissionFile
	previous, err := ReadPermissionStateFile(filepath.Dir(path))
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	} else if err == nil {
		f = *previous
	}
	if err != nil {
		return f, err
	}
	out, rc, runErr := d.run([]string{"permissions"})
	var states map[string]string
	var checkErr error
	if runErr != nil || rc != 0 {
		checkErr = fmt.Errorf("permissions command failed with rc=%d: %v", rc, runErr)
	} else {
		states = parsePermissionStates(out)
		if states == nil {
			checkErr = errors.New("permissions output is not valid JSON")
		}
	}
	f.StartedAt = d.startedAt
	f.CheckedAt = d.now()
	f.GrantTarget = target
	if checkErr != nil {
		f.Ready = false
		f.Error = checkErr.Error()
	} else {
		f.Items = states
		f.Ready = permissionReady(states)
		f.Error = ""
	}
	if err := writePermissionFile(path, f); err != nil {
		return f, fmt.Errorf("%w: %v", errPermissionWrite, err)
	}
	if checkErr != nil {
		return f, fmt.Errorf("%w: %v", errPermissionObservation, checkErr)
	}
	return f, nil
}

func lockGuideState(mu *sync.Mutex) {
	if mu != nil {
		mu.Lock()
	}
}

func unlockGuideState(mu *sync.Mutex) {
	if mu != nil {
		mu.Unlock()
	}
}

func nodeFileFingerprint(path string) (string, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("size=%d;mtime=%d", fi.Size(), fi.ModTime().UnixNano()), nil
}

// PermissionStateFile 是 permissions.json 的导出形状别名：cmd/aru doctor 的
// 测试用同一结构体经 json.Marshal 生成 fixture 字节（与 writePermissionFile
// 的序列化同源，形状不可能漂移）；生产读取走 ReadPermissionStateFile。
type PermissionStateFile = permissionFile

// ReadPermissionStateFile 读节点数据目录下 permissions.json（节点授权引导
// 循环写出的状态快照），供 cmd/aru doctor 只读展示，不在终端重新探测 TCC。
// 文件不存在时原样返回包装 os.ErrNotExist 的错误（调用方按「未跑过授权
// 引导」处理）；JSON 损坏时报带路径的解析错误。
func ReadPermissionStateFile(dataDir string) (*PermissionStateFile, error) {
	path := filepath.Join(dataDir, permissionStateFilename)
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f PermissionStateFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("invalid %s: %w; delete this file and restart the node", path, err)
	}
	return &f, nil
}

// writePermissionFile 原子写状态文件：临时文件（0600）+ rename。
func writePermissionFile(path string, f permissionFile) error {
	b, err := json.Marshal(f)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// resolveNodeExecutable 解析节点进程可执行文件真实路径（软链展开）作为
// grant_target；失败原样上抛，由引导循环 fail fast。
func resolveNodeExecutable() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(exe)
}

// execOpenCmd 是 open 设置页的生产执行器：argv 原样 exec（边界：引导侧组装
// 完整 argv，测试在注入点断言）。退出码语义同 execPermissionCmd：启动失败
// （非 ExitError）记 -1。
func execOpenCmd(ctx context.Context, argv []string) (int, error) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	err := cmd.Run()
	if err == nil {
		return 0, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), err
	}
	return -1, err
}

// execPermissionCmd 是生产执行器：argv 只含 agent-desktop 子命令参数，
// 执行器以前置 bin 启动进程，返回 stdout、退出码与错误；未启动成功
// （非 ExitError）时退出码记 -1。
func execPermissionCmd(ctx context.Context, bin string, argv []string) ([]byte, int, error) {
	cmd := exec.CommandContext(ctx, bin, argv...)
	out, err := cmd.Output()
	rc := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			rc = ee.ExitCode()
		} else {
			rc = -1
		}
	}
	return out, rc, err
}
