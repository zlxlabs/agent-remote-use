package cua

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	cuadecl "github.com/zlxlabs/agent-remote-use/adapter/cua/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

const (
	// sessionPrefix 是节点注入会话标签的前缀；去掉前缀即租约 ID（租约目录名）。
	sessionPrefix = "aru-"
	// binTimeout 是单次 call 子进程的时间上限，与 desktop 适配器和网关默认
	// 调用超时一致。杀掉 call 只断开客户端连接，不代表守护进程里的动作已停止，
	// 因此所有动作 Abortable=false，不能把它当成取消。
	binTimeout = 60 * time.Second
	// cleanupConfirmTimeout/cleanupPollInterval 是归还确认的上限与轮询间隔：
	// end_session 回 session_cleanup_pending 时重试确认的总时长（卡面定 10 秒）
	// 与两次确认之间的间隔。确认是读取，不是动作重发。
	cleanupConfirmTimeout = 10 * time.Second
	cleanupPollInterval   = 500 * time.Millisecond
)

// paramSpec 是调用方参数的 JSON 类型；enum 非空时值必须取自其中。
type paramSpec struct {
	kind string // string | integer | boolean | array（元素必须是字符串）
	enum []string
}

type actionSpec struct {
	params   map[string]paramSpec
	required []string
}

// actions 是首批动作的参数白名单，来源固定在 cua-driver-rs-v0.41.2 的
// live schema（调研报告 1.3 节，上游提交 86b5ea2d）。只放行窗口目标；
// timeout_ms 不放行（上游默认 1000ms，首期不暴露整个等待上限），
// screenshot_out_file 与 session 由节点注入。end_session 只用于节点内部
// 清理，不在这张表里。
var actions = map[string]actionSpec{
	"list_apps": {},
	"list_windows": {
		params: map[string]paramSpec{
			"pid": {kind: "integer"}, "app": {kind: "string"}, "on_screen_only": {kind: "boolean"},
		},
	},
	"get_window_state": {
		params: map[string]paramSpec{
			"pid": {kind: "integer"}, "window_id": {kind: "integer"},
			"query":                      {kind: "string"},
			"include_accessibility_tree": {kind: "boolean"},
			"include_screenshot":         {kind: "boolean"},
			"max_elements":               {kind: "integer"},
			"max_depth":                  {kind: "integer"},
			"max_dimension":              {kind: "integer"},
			"max_image_dimension":        {kind: "integer"},
			"tree_format":                {kind: "string", enum: []string{"markdown", "elements", "both"}},
			"since":                      {kind: "string"},
			"verbose":                    {kind: "boolean"},
			"full_output":                {kind: "boolean"},
			"display_only":               {kind: "boolean"},
			"screenshot_format":          {kind: "string", enum: []string{"png", "jpeg"}},
			"screenshot_quality":         {kind: "integer"},
		},
		required: []string{"pid", "window_id"},
	},
	"click": {
		params: map[string]paramSpec{
			"element_token": {kind: "string"}, "pid": {kind: "integer"}, "window_id": {kind: "integer"},
			"button":        {kind: "string", enum: []string{"left", "right", "middle"}},
			"count":         {kind: "integer"},
			"modifier":      {kind: "array"},
			"delivery_mode": {kind: "string", enum: []string{"background", "foreground"}},
		},
	},
	"type_text": {
		params: map[string]paramSpec{
			"text":          {kind: "string"},
			"element_token": {kind: "string"}, "pid": {kind: "integer"}, "window_id": {kind: "integer"},
			"delay_ms":      {kind: "integer"},
			"delivery_mode": {kind: "string", enum: []string{"background", "foreground"}},
		},
		required: []string{"text"},
	},
	"set_value": {
		params: map[string]paramSpec{
			"value": {kind: "string"}, "element_token": {kind: "string"},
			"pid": {kind: "integer"}, "window_id": {kind: "integer"},
			"delivery_mode": {kind: "string", enum: []string{"background", "foreground"}},
		},
		required: []string{"value", "element_token"},
	},
	"press_key": {
		params: map[string]paramSpec{
			"key": {kind: "string"}, "modifiers": {kind: "array"},
			"element_token": {kind: "string"}, "pid": {kind: "integer"}, "window_id": {kind: "integer"},
			"delivery_mode": {kind: "string", enum: []string{"background", "foreground"}},
		},
		required: []string{"key"},
	},
	"hotkey": {
		params: map[string]paramSpec{
			"keys":          {kind: "array"},
			"element_token": {kind: "string"}, "pid": {kind: "integer"}, "window_id": {kind: "integer"},
			"delivery_mode": {kind: "string", enum: []string{"background", "foreground"}},
		},
		required: []string{"keys"},
	},
	"scroll": {
		params: map[string]paramSpec{
			"direction":     {kind: "string", enum: []string{"up", "down", "left", "right"}},
			"by":            {kind: "string", enum: []string{"line", "page"}},
			"amount":        {kind: "integer"},
			"element_token": {kind: "string"}, "pid": {kind: "integer"}, "window_id": {kind: "integer"},
			"delivery_mode": {kind: "string", enum: []string{"background", "foreground"}},
		},
		required: []string{"direction"},
	},
}

// Call 是校验后待执行的调用。screenshotOut 是节点为本调用生成的截图落盘
// 路径（包内字段）；空表示本次不产生截图。
type Call struct {
	Tool          string
	JSON          []byte
	Socket        string
	screenshotOut string
}

// Argv 是发给 cua-driver 的精确进程参数：直接 exec，不经过 shell、MCP 或 SDK。
// `call` 不会拉起守护进程；连不上时上游报错退出，按至多一次语义返回不可用。
func (c *Call) Argv() []string {
	argv := []string{"call", c.Tool, string(c.JSON)}
	if c.Socket != "" {
		argv = append(argv, "--socket", c.Socket)
	}
	return argv
}

type Adapter struct {
	cfg           Config
	DataDir       string
	goos          string
	healthTimeout time.Duration
	execer        func(bin string, argv []string) ([]byte, error)
	now           func() time.Time
	pause         func(time.Duration)
}

// New 校验 bin 存在（LoadConfig 已保证绝对路径）；不存在按工具不可用报错，
// 由调用方决定 fail fast 还是跳过挂载。
func New(cfg Config, dataDir string) (*Adapter, error) {
	st, err := os.Stat(cfg.Bin)
	if err != nil {
		return nil, proto.NewError(proto.TOOL_UNAVAILABLE, "cua-driver binary not found: "+cfg.Bin)
	}
	if st.IsDir() {
		return nil, proto.NewError(proto.TOOL_UNAVAILABLE, "cua-driver binary is a directory: "+cfg.Bin)
	}
	return &Adapter{cfg: cfg, DataDir: dataDir, goos: runtime.GOOS, healthTimeout: healthTimeout, now: time.Now, pause: time.Sleep}, nil
}

func (*Adapter) Decl() proto.AdapterDecl { return cuadecl.Declaration }

// BindSession 把节点生成的会话标签注入参数：值为 aru-<租约ID>。调用方自带
// session 一律拒绝，上一持有者的会话标签不能被下一持有者复用。
func BindSession(params []byte, leaseID string) ([]byte, error) {
	if leaseID == "" {
		return nil, proto.NewError(proto.BAD_REQUEST, "lease id required for cua session")
	}
	raw, err := parseObject(params)
	if err != nil {
		return nil, err
	}
	if _, ok := raw["session"]; ok {
		return nil, proto.NewError(proto.BAD_REQUEST, "parameter not allowed: session is filled by the node with the lease id; use device_tools to list allowed parameters")
	}
	b, err := json.Marshal(sessionPrefix + leaseID)
	if err != nil {
		return nil, err
	}
	raw["session"] = b
	return json.Marshal(raw)
}

func (a *Adapter) Invoke(tool string, params []byte) ([]byte, error) {
	call, err := a.BuildCall(tool, params)
	if err != nil {
		return nil, err
	}
	out, err := a.run(a.cfg.Bin, call.Argv())
	if err != nil {
		return nil, err
	}
	return a.result(tool, call, out)
}

// BuildCall 校验动作与参数白名单并重新序列化：
//   - tool 必须在首批动作表里；
//   - session 必须已由节点注入（BindSession），缺失即拒绝；
//   - 每个参数只接受声明过的名字与 JSON 类型，未知字段 BAD_REQUEST；
//   - click 需要窗口目标（element_token 或 pid+window_id 至少其一）；
//   - hotkey 的 keys 至少两项（修饰键+一个非修饰键）；
//   - get_window_state 在 include_screenshot 非 false 时由本方法生成租约
//     目录内本次调用专属的截图输出路径（调用方给的 screenshot_out_file
//     被白名单拒绝）。
func (a *Adapter) BuildCall(tool string, params []byte) (*Call, error) {
	spec, ok := actions[tool]
	if !ok {
		return nil, proto.NewError(proto.BAD_REQUEST, "unknown cua action")
	}
	raw, err := parseObject(params)
	if err != nil {
		return nil, err
	}
	sessionRaw, ok := raw["session"]
	if !ok {
		return nil, proto.NewError(proto.BAD_REQUEST, "session is filled by node")
	}
	var session string
	if err := json.Unmarshal(sessionRaw, &session); err != nil || session == "" {
		return nil, proto.NewError(proto.BAD_REQUEST, "session is filled by node")
	}
	delete(raw, "session")
	clean, err := validateParams(tool, spec, raw)
	if err != nil {
		return nil, err
	}
	if tool == "click" {
		if err := requireClickTarget(clean); err != nil {
			return nil, err
		}
	}
	if tool == "hotkey" {
		if err := requireHotkeyKeys(clean); err != nil {
			return nil, err
		}
	}
	clean["session"] = sessionRaw
	call := &Call{Tool: tool, Socket: a.cfg.Socket}
	if tool == "get_window_state" && includesScreenshot(clean) {
		leaseID := strings.TrimPrefix(session, sessionPrefix)
		path, err := capturePath(a.DataDir, leaseID)
		if err != nil {
			return nil, err
		}
		b, err := json.Marshal(path)
		if err != nil {
			return nil, err
		}
		clean["screenshot_out_file"] = b
		call.screenshotOut = path
	}
	j, err := json.Marshal(clean)
	if err != nil {
		return nil, err
	}
	call.JSON = j
	return call, nil
}

// includesScreenshot 报告这次 get_window_state 会不会产生截图：显式 false
// 关闭；缺省或显式 true 都会产生（上游默认 true），必须由节点给出落盘
// 路径，否则上游会返回内联 base64 图片。
func includesScreenshot(clean map[string]json.RawMessage) bool {
	raw, ok := clean["include_screenshot"]
	if !ok {
		return true
	}
	var b bool
	if json.Unmarshal(raw, &b) != nil {
		return true
	}
	return b
}

// capturePath 在租约目录内生成本次调用专属的截图路径；随机文件名避免同一
// 租约的并发调用覆盖同一文件导致上传错图。
func capturePath(dataDir, leaseID string) (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	dir := filepath.Join(dataDir, "leases", leaseID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", proto.NewError(proto.INTERNAL, "lease dir: "+err.Error())
	}
	return filepath.Join(dir, "capture-"+hex.EncodeToString(b[:])+".png"), nil
}

func validateParams(tool string, spec actionSpec, raw map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	clean := make(map[string]json.RawMessage, len(raw))
	for k, v := range raw {
		ps, ok := spec.params[k]
		if !ok {
			return nil, proto.NewError(proto.BAD_REQUEST, "parameter not allowed: "+k+" is not declared for action "+tool+"; use device_tools to list available actions and parameters")
		}
		if err := checkValue(k, ps, v); err != nil {
			return nil, err
		}
		clean[k] = v
	}
	for _, req := range spec.required {
		if _, ok := clean[req]; !ok {
			return nil, proto.NewError(proto.BAD_REQUEST, "missing parameter: "+req)
		}
	}
	return clean, nil
}

func checkValue(k string, ps paramSpec, v json.RawMessage) error {
	v = bytes.TrimSpace(v)
	switch ps.kind {
	case "string":
		var s string
		if err := json.Unmarshal(v, &s); err != nil {
			return proto.NewError(proto.BAD_REQUEST, "parameter "+k+" must be a string")
		}
	case "integer":
		if len(v) == 0 || (v[0] != '-' && (v[0] < '0' || v[0] > '9')) {
			return proto.NewError(proto.BAD_REQUEST, "parameter "+k+" must be an integer")
		}
		var n json.Number
		if err := json.Unmarshal(v, &n); err != nil {
			return proto.NewError(proto.BAD_REQUEST, "parameter "+k+" must be an integer")
		}
		if _, err := n.Int64(); err != nil {
			return proto.NewError(proto.BAD_REQUEST, "parameter "+k+" must be an integer")
		}
	case "boolean":
		var b bool
		if err := json.Unmarshal(v, &b); err != nil {
			return proto.NewError(proto.BAD_REQUEST, "parameter "+k+" must be a boolean")
		}
	case "array":
		var arr []json.RawMessage
		if err := json.Unmarshal(v, &arr); err != nil {
			return proto.NewError(proto.BAD_REQUEST, "parameter "+k+" must be an array")
		}
		for i, item := range arr {
			var s string
			if err := json.Unmarshal(item, &s); err != nil {
				return proto.NewError(proto.BAD_REQUEST, fmt.Sprintf("parameter %s[%d] must be a string", k, i))
			}
		}
	}
	if len(ps.enum) > 0 {
		var s string
		if err := json.Unmarshal(v, &s); err != nil {
			return proto.NewError(proto.BAD_REQUEST, "parameter "+k+" must be a string")
		}
		for _, e := range ps.enum {
			if s == e {
				return nil
			}
		}
		return proto.NewError(proto.BAD_REQUEST, "parameter "+k+" must be one of: "+strings.Join(ps.enum, ", "))
	}
	return nil
}

// requireClickTarget：click 的目标只公开 pid+window_id 或 element_token；
// 两者都缺时没有可定位的目标（desktop 目标与坐标点击都不放行）。
func requireClickTarget(clean map[string]json.RawMessage) error {
	_, token := clean["element_token"]
	_, pid := clean["pid"]
	_, wid := clean["window_id"]
	if token || (pid && wid) {
		return nil
	}
	return proto.NewError(proto.BAD_REQUEST, "click requires element_token or pid and window_id")
}

// requireHotkeyKeys：上游要求至少两项（修饰键+一个非修饰键）。
func requireHotkeyKeys(clean map[string]json.RawMessage) error {
	var keys []string
	if err := json.Unmarshal(clean["keys"], &keys); err != nil {
		return proto.NewError(proto.BAD_REQUEST, "parameter keys must be an array of strings")
	}
	if len(keys) < 2 {
		return proto.NewError(proto.BAD_REQUEST, "hotkey requires at least two keys")
	}
	return nil
}

// result 处理成功退出（exit 0）的 stdout：必须是 JSON 对象并原样作为结果；
// effect=refused 视为失败返回；带截图输出的 get_window_state 核实文件确实
// 写好（上游 CLI 解码/落盘失败不影响成功退出码）并把上游路径字段归一化为
// 声明的 screenshot_file_path，finish 据此经现有文件通道上传。
func (a *Adapter) result(tool string, call *Call, out []byte) ([]byte, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(bytes.TrimSpace(out), &m); err != nil || m == nil {
		return nil, proto.NewError(proto.INTERNAL, fmt.Sprintf("cua-driver output is not a JSON object (stdout_bytes=%d)", len(out)))
	}
	var effect string
	if raw, ok := m["effect"]; ok && json.Unmarshal(raw, &effect) == nil && effect == "refused" {
		msg := "cua-driver refused the action"
		if code := upstreamErrorCode(m); code != "" {
			msg += " (upstream_code=" + code + ")"
		}
		return nil, proto.NewError(proto.TOOL_UNAVAILABLE, msg)
	}
	if tool == "get_window_state" && call.screenshotOut != "" {
		if err := verifyScreenshot(m, call.screenshotOut); err != nil {
			return nil, err
		}
		return json.Marshal(m)
	}
	return out, nil
}

// verifyScreenshot 核实守护进程把截图写到了节点给的路径：上游报
// screenshot_error、结果里没有路径、路径与注入值不一致（防止上游输出把
// 节点导向任意本机文件）、文件缺失或为空，都按不可用报错。核实通过后把
// 上游的 file_path 换成声明名 screenshot_file_path（移除原字段），调用方
// 只见文件 ID。
func verifyScreenshot(m map[string]json.RawMessage, want string) error {
	if raw, ok := m["screenshot_error"]; ok && string(bytes.TrimSpace(raw)) != "null" {
		return proto.NewError(proto.TOOL_UNAVAILABLE, "cua-driver reported screenshot_error")
	}
	value, ok := m["screenshot_file_path"]
	if !ok {
		value, ok = m["file_path"]
	}
	if !ok || string(bytes.TrimSpace(value)) == "null" {
		return proto.NewError(proto.TOOL_UNAVAILABLE, "cua-driver result has no screenshot file path")
	}
	var got string
	if err := json.Unmarshal(value, &got); err != nil || got == "" {
		return proto.NewError(proto.INTERNAL, "cua-driver screenshot file path is not a string")
	}
	if got != want {
		return proto.NewError(proto.TOOL_UNAVAILABLE, "cua-driver screenshot path does not match the node-provided path")
	}
	st, err := os.Stat(got)
	if err != nil {
		return proto.NewError(proto.TOOL_UNAVAILABLE, "cua-driver screenshot file is missing")
	}
	if st.Size() == 0 {
		return proto.NewError(proto.TOOL_UNAVAILABLE, "cua-driver screenshot file is empty")
	}
	b, err := json.Marshal(got)
	if err != nil {
		return err
	}
	m["screenshot_file_path"] = b
	delete(m, "file_path")
	return nil
}

func parseObject(params []byte) (map[string]json.RawMessage, error) {
	raw := map[string]json.RawMessage{}
	params = bytes.TrimSpace(params)
	if len(params) == 0 || bytes.Equal(params, []byte("null")) {
		return raw, nil
	}
	if err := json.Unmarshal(params, &raw); err != nil {
		return nil, proto.NewError(proto.BAD_REQUEST, "cua params must be an object")
	}
	return raw, nil
}

func upstreamErrorCode(m map[string]json.RawMessage) string {
	var body struct {
		Code string `json:"code"`
	}
	if json.Unmarshal(m["error"], &body) != nil {
		return ""
	}
	return body.Code
}

func (a *Adapter) run(bin string, argv []string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), binTimeout)
	defer cancel()
	return a.runCommand(exec.CommandContext(ctx, bin, argv...))
}

func (a *Adapter) runCommand(cmd *exec.Cmd) ([]byte, error) {
	if a.execer != nil {
		return a.execer(cmd.Path, cmd.Args[1:])
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		return stdout.Bytes(), exitError(err, stdout.Bytes(), stderr.Bytes())
	}
	return stdout.Bytes(), nil
}

// exitError 把非零退出映射到既有 proto 错误码（不新增码）。原始 stderr 既
// 不进日志也不回给调用方（可能含界面文字或本机路径），只保留退出码、上游
// 结构化错误码和 stderr 长度。真机录制形状（testdata/macos-0.41.2/）与映射：
//
//   - 退出 1 + {"status":"refused","refusal":{"code","message"},"hint"}：
//     refusal.code 是 invalid_arguments 或 stale_element_token（调用方参数/
//     状态问题）→ BAD_REQUEST；其他 refusal.code → TOOL_UNAVAILABLE；
//   - 退出 1 + 顶层 code 的定位失败（如 window_id_not_found）→ NOT_FOUND；
//   - 退出 1 + 纯文本 stdout（Mac：截图路径不可写等）→ TOOL_UNAVAILABLE，
//     文本不回给调用方；Windows 的两种纯文本形状按前缀映射，见
//     mapPlainTextFailure（前缀表集中一处，来源 Windows 真机录制）；
//   - 退出 2（位置 JSON 解析失败，bad_json 录制）、退出 64（CLI 用法）→
//     BAD_REQUEST。
//
// 返回给调用方的错误信息只带上游 code 和 hint，不带 message 原文；日志只见
// code。不认识的 JSON 形状按通用映射处理，不重试。
func exitError(err error, stdout, stderr []byte) error {
	exitCode := -1
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		exitCode = exitErr.ExitCode()
	}
	if exitCode == 1 && len(stdout) == 0 && bytes.HasPrefix(stderr, []byte(daemonNotRunningPrefix)) {
		return daemonNotRunningFailure()
	}
	trimmed := bytes.TrimSpace(stdout)
	var m map[string]json.RawMessage
	_ = json.Unmarshal(trimmed, &m)
	if exitCode == 1 && m != nil {
		if mapped := mapUpstreamFailure(m); mapped != nil {
			return mapped
		}
	}
	if exitCode == 1 && m == nil {
		if mapped := mapPlainTextFailure(trimmed); mapped != nil {
			return mapped
		}
	}
	detail := fmt.Sprintf("cua-driver exit=%d stderr_bytes=%d", exitCode, len(stderr))
	if upstream := upstreamErrorCode(m); upstream != "" {
		detail += " upstream_code=" + upstream
	}
	if exitCode == 2 || exitCode == 64 {
		return proto.NewError(proto.BAD_REQUEST, detail)
	}
	return proto.NewError(proto.TOOL_UNAVAILABLE, detail)
}

// mapUpstreamFailure 按真机录制映射退出 1 且 stdout 是 JSON 对象的形状；
// 形状不认识时返回 nil 走通用映射。session_cleanup_pending 属于归还清理
// 流程（CleanupSession 自行有界重试确认），万一从调用路径漏出按通用映射
// 处理。
func mapUpstreamFailure(m map[string]json.RawMessage) error {
	var refusal struct {
		Code string `json:"code"`
	}
	if raw, ok := m["refusal"]; ok && json.Unmarshal(raw, &refusal) == nil && refusal.Code != "" {
		switch refusal.Code {
		case "invalid_arguments", "stale_element_token":
			return upstreamFailure(proto.BAD_REQUEST, "refused "+refusal.Code, m)
		default:
			return upstreamFailure(proto.TOOL_UNAVAILABLE, "refused "+refusal.Code, m)
		}
	}
	var code string
	if err := json.Unmarshal(m["code"], &code); err == nil && code != "" {
		if code == "session_cleanup_pending" {
			return nil
		}
		return upstreamFailure(proto.NOT_FOUND, code, m)
	}
	return nil
}

// mapPlainTextFailure 映射退出 1 且 stdout 非 JSON 的纯文本形状。前缀表
// 集中一处，形状来源 Windows 真机录制（testdata/windows-0.41.2/ 的
// no_window.out、set_value.out，cua-driver 0.41.2 windows-x86_64；Mac 同
// 场景输出 JSON，见 mapUpstreamFailure）。返回给调用方的错误信息只带
// 归一化原因代号，不带上游纯文本原文（可能含界面文字），日志同样只记
// 代号；前缀不匹配时返回 nil 走通用映射（TOOL_UNAVAILABLE）。
func mapPlainTextFailure(stdout []byte) error {
	if bytes.HasPrefix(stdout, []byte("No window with window_id ")) {
		return proto.NewError(proto.NOT_FOUND, "cua-driver window_not_found")
	}
	if bytes.Contains(stdout, []byte("does not implement ValuePattern")) {
		return proto.NewError(proto.BAD_REQUEST, "cua-driver pattern_unsupported")
	}
	return nil
}

// upstreamFailure 组装返回给调用方的错误信息：只有上游 code 和 hint，
// 不带上游 message 原文（可能回显参数名以外的内容）。
func upstreamFailure(protoCode, upstreamCode string, m map[string]json.RawMessage) error {
	msg := "cua-driver " + upstreamCode
	var hint string
	if json.Unmarshal(m["hint"], &hint) == nil && hint != "" {
		msg += "; hint: " + hint
	}
	return proto.NewError(protoCode, msg)
}

// CleanupSession 实现节点回收序列的适配器清理：租约归还时对上游调
// end_session（幂等，重复调用只读会话状态，不重发任何动作）清理该会话，
// 直到退出码 0 且 active:false 才算清理完成。守护进程还有动作未结束时
// end_session 退出 1 并返回
// {"code":"session_cleanup_pending","cleanup_complete":false,...}
// （issue #65 停止语义实测），在 cleanupConfirmTimeout（默认 10 秒）内按
// cleanupPollInterval 间隔重新调用确认；超时仍未完成返回错误（只带上游
// code，不带 hint/message），资源按现有机制隔离。只清理会话，不停止部署方
// 预启动的共享守护进程。上游 cua-driver-rs-v0.41.2 把 lifecycle_records
// 放在进程内 OnceLock<Mutex<HashMap<...>>>（libs/cua-driver/rust/crates/
// cua-driver-core/src/session.rs:358-361），ended-session 状态也同为进程内
// OnceLock（同文件:990-1011）；daemon 的 build_driver 在启动时新建 runtime
// （libs/cua-driver/rust/crates/cua-driver/src/main.rs:323-340），没有从磁盘
// 恢复旧会话的路径。daemon 消失时其会话与在途 daemon dispatch 不会被重放，
// 因此匹配 daemon_not_running 可视为该 daemon 会话已清理。时钟与暂停点可注入，测试不真睡。
func (a *Adapter) CleanupSession(leaseID, resource string) error {
	if resource != cuadecl.Declaration.Resource {
		return proto.NewError(proto.BAD_REQUEST, "cua cleanup requires the desktop:cua resource")
	}
	if leaseID == "" {
		return proto.NewError(proto.BAD_REQUEST, "lease id required for cua session cleanup")
	}
	params, err := json.Marshal(map[string]string{"session": sessionPrefix + leaseID})
	if err != nil {
		return err
	}
	argv := []string{"call", "end_session", string(params)}
	if a.cfg.Socket != "" {
		argv = append(argv, "--socket", a.cfg.Socket)
	}
	deadline := a.now().Add(cleanupConfirmTimeout)
	for {
		out, err := a.run(a.cfg.Bin, argv)
		if err == nil {
			var m struct {
				Active *bool `json:"active"`
			}
			if json.Unmarshal(bytes.TrimSpace(out), &m) != nil || m.Active == nil {
				return proto.NewError(proto.INTERNAL, "cua-driver end_session output has no active field")
			}
			if !*m.Active {
				return nil
			}
		} else if errors.Is(err, errDaemonNotRunning) {
			return nil
		} else if !cleanupPending(out) {
			return err
		}
		if !a.now().Before(deadline) {
			return proto.NewError(proto.TOOL_UNAVAILABLE,
				fmt.Sprintf("cua-driver session cleanup still pending after %s upstream_code=session_cleanup_pending", cleanupConfirmTimeout))
		}
		a.pause(cleanupPollInterval)
	}
}

// cleanupPending 报告 end_session 的退出输出是否为 session_cleanup_pending
// （守护进程还在执行该会话的动作）。
func cleanupPending(stdout []byte) bool {
	var m struct {
		Code string `json:"code"`
	}
	return json.Unmarshal(bytes.TrimSpace(stdout), &m) == nil && m.Code == "session_cleanup_pending"
}
