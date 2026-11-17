package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

// Mac 授权引导（#144 M2c）：LaunchAgent 启动的节点自己检测 agent-desktop
// 的 TCC 授权状态、发起一次 --request、打开一次 --guide 设置页，然后按间隔
// 轮询，把逐项状态写入 <data-dir>/permissions.json；aru join 只读该文件展示
// 进度。判定只认 `permissions` stdout JSON 的 data.<item>.state——顶层 ok
// 为 true 不代表已授权；某项就绪当且仅当 state == "granted"，denied /
// unknown / 缺字段 / 未知值一律未就绪（fail closed）。每次进程启动至多一次
// --request 与一次 --guide，不循环弹窗。
const (
	permissionStateFilename     = "permissions.json"
	permissionGuidePollInterval = 2 * time.Second
	permissionGuidePollDeadline = 10 * time.Minute
	joinDefaultWaitPermissions  = 10 * time.Minute
)

// permissionRequiredItems 必须全部 granted 才算就绪；automation 只展示不阻塞。
var permissionRequiredItems = []string{"accessibility", "screen_recording"}

// permissionFile 是 permissions.json 的落盘形状：节点写，join 读。
type permissionFile struct {
	Items     map[string]string `json:"items"`
	CheckedAt time.Time         `json:"checked_at"`
	Requested bool              `json:"requested"`
	Guided    bool              `json:"guided"`
	Ready     bool              `json:"ready"`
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

// permissionGuideDeps 是引导循环的全部外部依赖：执行器、时钟与日志都可注入，
// 测试不靠 sleep，也不碰真实 agent-desktop。
type permissionGuideDeps struct {
	dataDir  string
	run      func(argv []string) ([]byte, int, error)
	now      func() time.Time
	sleep    func(time.Duration)
	interval time.Duration
	deadline time.Duration
	log      func(msg string)
}

// runPermissionGuide 执行引导序列：检测 → 未就绪则一次 --request、一次
// --guide → 按间隔轮询检测，就绪或截止即停。每次检测后原子重写状态文件。
// 检测执行失败或输出不可解析时停止引导（记日志，不重试、不上抛——引导是
// 辅助路径，节点照常上线，doctor 负责把状态报给人）。
func runPermissionGuide(ctx context.Context, d permissionGuideDeps) {
	requested, guided := false, false
	deadline := d.now().Add(d.deadline)
	path := filepath.Join(d.dataDir, permissionStateFilename)
	for {
		out, rc, err := d.run([]string{"permissions"})
		if err != nil {
			d.log(fmt.Sprintf("permission-check-failed rc=%d err=%v; permission guide stopped", rc, err))
			return
		}
		states := parsePermissionStates(out)
		if states == nil {
			d.log("permission-check-unparseable; permission guide stopped")
			return
		}
		ready := permissionReady(states)
		if err := writePermissionFile(path, permissionFile{
			Items:     states,
			CheckedAt: d.now(),
			Requested: requested,
			Guided:    guided,
			Ready:     ready,
		}); err != nil {
			d.log("permission-state-write-failed " + err.Error())
			return
		}
		if ready {
			d.log("permission-ready")
			return
		}
		// --request / --guide 的输出与退出码不解析，只记录是否执行与结果；
		// 各至多一次，失败也继续轮询（轮询本身会暴露工具是否可用）。
		if !requested {
			requested = true
			reqOut, reqRC, reqErr := d.run([]string{"permissions", "--request"})
			d.log(fmt.Sprintf("permission-request rc=%d err=%v out=%dB", reqRC, reqErr, len(reqOut)))
		}
		if !guided {
			guided = true
			_, gRC, gErr := d.run([]string{"permissions", "--guide"})
			d.log(fmt.Sprintf("permission-guide rc=%d err=%v", gRC, gErr))
		}
		if ctx.Err() != nil {
			return
		}
		if d.now().Add(d.interval).After(deadline) {
			d.log("permission-guide-deadline")
			return
		}
		d.sleep(d.interval)
	}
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
		return nil, fmt.Errorf("invalid %s: %w", path, err)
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
