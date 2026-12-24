package agentdevice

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
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/zlxlabs/agent-remote-use/adapter/agentdevice/decl"
	"github.com/zlxlabs/agent-remote-use/proto"
)

const (
	// sessionPrefix 是节点注入会话标签的前缀；去掉前缀即租约 ID（租约目录名）。
	sessionPrefix = "aru-"
	// binTimeout 是单次 CLI 子进程的时间上限，与 desktop/cua 适配器和网关
	// 默认调用超时一致。杀掉 CLI 只断开客户端连接，daemon 里的动作照常执行
	// 甚至可能已到达设备（契约文档 runner 卡死案例），因此所有动作
	// Abortable=false，不能把它当成取消；在途被杀按 RESULT_UNKNOWN 处理，
	// 回收引擎按超时即隔离兜底。wait 上限 maxWaitMs 保证合法调用能在其内完成。
	binTimeout = 60 * time.Second
	// maxWaitMs 是 wait 动作毫秒上限：60 秒子进程上限内留足启动余量。
	maxWaitMs = 30000

	versionFailureCooldown = 30 * time.Second
)

var (
	// refRe 与 decl.RefPattern 同形：快照 ref 只有 @e<N> 一种（testdata 全部录制）。
	refRe = regexp.MustCompile(decl.RefPattern)
	// bundleIDRe 与 decl.BundleIDPattern 同形。
	bundleIDRe = regexp.MustCompile(decl.BundleIDPattern)
)

// paramSpec 是调用方参数的声明：kind 是 JSON 类型；enum 非空时值必须取自
// 其中；check 对 string 值做附加校验（ref/bundle id/selector）；数值参数用
// minExclusive/maxInclusive 限界（nil 表示不设界）。
type paramSpec struct {
	kind         string // string | integer | number | boolean
	enum         []string
	check        func(string) error
	minExclusive *float64
	maxInclusive *float64
}

type actionSpec struct {
	params   map[string]paramSpec
	required []string
}

func checkRef(v string) error {
	if !refRe.MatchString(v) {
		return proto.NewError(proto.BAD_REQUEST, "parameter must be a snapshot ref like @e12")
	}
	return nil
}

func checkBundleID(v string) error {
	if !bundleIDRe.MatchString(v) {
		return proto.NewError(proto.BAD_REQUEST, "parameter bundle_id must be a reverse-DNS bundle id like com.apple.MobileAddressBook")
	}
	return nil
}

// checkSelector 实现 `is` 的红线：只收 selector 表达式，拒裸 ref
// （契约红线 1，上游对裸 ref 返回 INVALID_ARGS，录制 06）。
func checkSelector(v string) error {
	if refRe.MatchString(v) {
		return proto.NewError(proto.BAD_REQUEST, "parameter selector must be a selector expression (is does not accept a bare ref), e.g. label=\"添加\"")
	}
	return nil
}

func strSpec(extra func(string) error) paramSpec { return paramSpec{kind: "string", check: extra} }

func numSpec(minExclusive, maxInclusive *float64) paramSpec {
	return paramSpec{kind: "number", minExclusive: minExclusive, maxInclusive: maxInclusive}
}

// intSpec 声明整数参数的半开区间 (minExclusive, maxInclusive]；ms >= 1
// 由 minExclusive=0 表达。
func intSpec(minExclusive, maxInclusive int) paramSpec {
	return paramSpec{
		kind:         "integer",
		minExclusive: ptr(float64(minExclusive)),
		maxInclusive: ptr(float64(maxInclusive)),
	}
}

// actions 是动作参数白名单，只收 testdata/0.21.37 录制过的参数子集：
// 未录制的形状不开放（录制里 press 全部带 --settle、is 只有 visible、
// get 只有 text、scroll 只有 down 0.4，所以 settle/predicate/property
// 由节点固定，不暴露给调用方）。session 由节点注入，不在这张表里。
var actions = map[string]actionSpec{
	"open": {
		params:   map[string]paramSpec{"bundle_id": strSpec(checkBundleID)},
		required: []string{"bundle_id"},
	},
	"snapshot": {},
	"get": {
		params:   map[string]paramSpec{"ref": strSpec(checkRef)},
		required: []string{"ref"},
	},
	"is": {
		params:   map[string]paramSpec{"selector": strSpec(checkSelector)},
		required: []string{"selector"},
	},
	"press": {
		params:   map[string]paramSpec{"ref": strSpec(checkRef)},
		required: []string{"ref"},
	},
	"fill": {
		params: map[string]paramSpec{
			"ref":  strSpec(checkRef),
			"text": strSpec(nil),
		},
		required: []string{"ref", "text"},
	},
	"type": {
		params:   map[string]paramSpec{"text": strSpec(nil)},
		required: []string{"text"},
	},
	"scroll": {
		params: map[string]paramSpec{
			"direction": {kind: "string", enum: []string{"down"}},
			"amount":    numSpec(ptr(0.0), ptr(1.0)),
		},
		required: []string{"direction", "amount"},
	},
	"back": {},
	"wait": {
		params: map[string]paramSpec{
			"ms": intSpec(0, maxWaitMs),
		},
		required: []string{"ms"},
	},
	"screenshot": {},
}

func ptr(f float64) *float64 { return &f }

// call 是校验后待执行的调用。screenshotOut 是节点为本调用生成的截图落盘
// 路径（包内字段）；空表示本次不产生截图。
type call struct {
	argv          []string
	screenshotOut string
	session       string
}

// 多个绑定 target 共享同一版本检查结果与失败冷却。
type adapterLife struct {
	healthMu sync.Mutex
	ready    bool
	probeErr error
	retryAt  time.Time
	framesMu sync.Mutex
	frames   map[string]*callerFrame
}

type Adapter struct {
	cfg      Config
	DataDir  string
	execer   func(bin string, argv []string, env []string) ([]byte, error)
	resource string
	life     *adapterLife
}

// New 校验 bin 存在（LoadConfig 已保证绝对路径）；不存在按工具不可用报错，
// 由调用方决定 fail fast 还是跳过挂载。单 target 时绑定该 resource，多
// target 须再调 Bind。
func New(cfg Config, dataDir string) (*Adapter, error) {
	st, err := os.Stat(cfg.Bin)
	if err != nil {
		return nil, proto.NewError(proto.TOOL_UNAVAILABLE, "agent-device binary not found: "+cfg.Bin)
	}
	if st.IsDir() {
		return nil, proto.NewError(proto.TOOL_UNAVAILABLE, "agent-device binary is a directory: "+cfg.Bin)
	}
	a := &Adapter{cfg: cfg, DataDir: dataDir, life: &adapterLife{frames: map[string]*callerFrame{}}}
	if len(cfg.Targets) == 1 {
		a.resource = cfg.Targets[0].Resource
	}
	return a, nil
}

// Bind 返回绑定到指定 resource 的 invoker，共享 daemon 配置与版本探活。
func (a *Adapter) Bind(resource string) *Adapter {
	cp := *a
	cp.resource = resource
	return &cp
}

func (a *Adapter) Decl() proto.AdapterDecl {
	if a.resource == "" {
		return decl.Declaration
	}
	return decl.ForResource(a.resource)
}

func (a *Adapter) Start() error { return a.Health() }

// Health 缓存成功的版本检查；失败后只在冷却到期时重新执行 --version。
func (a *Adapter) Health() error {
	life := a.life
	life.healthMu.Lock()
	defer life.healthMu.Unlock()
	if life.ready || time.Now().Before(life.retryAt) {
		return life.probeErr
	}
	life.probeErr = a.startVersion()
	life.ready = life.probeErr == nil
	if !life.ready {
		life.retryAt = time.Now().Add(versionFailureCooldown)
	}
	return life.probeErr
}

func (a *Adapter) startVersion() error {
	out, err := a.run(a.cfg.Bin, []string{"--version"})
	if err != nil {
		return proto.NewError(proto.TOOL_UNAVAILABLE, "agent-device version check failed: "+err.Error())
	}
	if got := strings.TrimSpace(string(out)); got != PinnedVersion {
		return proto.NewError(proto.TOOL_UNAVAILABLE,
			"agent-device version mismatch: want "+PinnedVersion+" got "+got)
	}
	return nil
}

// Close 与 Start 成对满足节点的 adapterLifecycle 接口（接口要求两方法齐全
// 才会调用 Start）；本适配器无常驻资源，无事可做。
func (*Adapter) Close() error { return nil }

// BindSession 把节点生成的会话标签注入参数：值为 aru-<租约ID>。调用方自带
// session/udid/state-dir 一律拒绝——三者都是节点注入值（不变式 4），上一
// 持有者的会话标签不能被下一持有者复用。
func BindSession(params []byte, leaseID string) ([]byte, error) {
	if leaseID == "" {
		return nil, proto.NewError(proto.BAD_REQUEST, "lease id required for agentdevice session")
	}
	raw, err := parseObject(params)
	if err != nil {
		return nil, err
	}
	for _, k := range []string{"session", "udid", "serial", "platform", "state-dir"} {
		if _, ok := raw[k]; ok {
			return nil, proto.NewError(proto.BAD_REQUEST, "parameter not allowed: "+k+" is filled by the node with the lease; use device_tools to list allowed parameters")
		}
	}
	b, err := json.Marshal(sessionPrefix + leaseID)
	if err != nil {
		return nil, err
	}
	raw["session"] = b
	return json.Marshal(raw)
}

func (a *Adapter) Invoke(tool string, params []byte) ([]byte, error) {
	c, err := a.buildCall(tool, params)
	if err != nil {
		return nil, err
	}
	out, err := a.run(a.cfg.Bin, c.argv)
	if err != nil {
		return nil, err
	}
	if err := rejectStaleSuccess(tool, out); err != nil {
		return nil, err
	}
	result, err := a.envelope(c, out)
	if err != nil {
		return nil, err
	}
	if tool == "snapshot" {
		a.rememberSnapshot(c.session, result)
	}
	return result, nil
}

// buildCall 校验动作与参数白名单并组装 argv：
//   - tool 必须在白名单表里；
//   - session 必须已由节点注入（BindSession），缺失即拒绝；
//   - 每个参数只接受声明过的名字与 JSON 类型，未知字段 BAD_REQUEST；
//   - 位置参数与固定 flag 完全按 testdata/0.21.37 的录制形状
//     （press 固定 --settle、is 固定 visible、get 固定 text、back 固定
//     --in-app、snapshot 固定 -i；iOS open 不带 --timeout（录制 01 有而
//     38/42/51/34 均无，按多数形状），安卓 open 固定 --timeout 180000，
//     ios-device open 固定 --timeout 600000，位置各跟本资源主成功录制；
//     ios-device 设备选择只在 open（invokeDeviceArgs），其余命令不带）；
//   - screenshot 由节点生成本次调用专属的落盘路径（调用方不给路径）。
func (a *Adapter) buildCall(tool string, params []byte) (*call, error) {
	spec, ok := a.actionTable()[tool]
	if !ok {
		return nil, proto.NewError(proto.BAD_REQUEST, "unknown agentdevice action")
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
	if tool == "open" {
		if err := a.guardOpen(mustString(clean["bundle_id"])); err != nil {
			return nil, err
		}
	}
	if refRaw, ok := clean["ref"]; ok && tool != "snapshot" {
		pinned, err := a.pinRef(session, params, mustString(refRaw))
		if err != nil {
			return nil, err
		}
		b, err := json.Marshal(pinned)
		if err != nil {
			return nil, err
		}
		clean["ref"] = b
	}
	c := &call{session: session}
	argv := []string{tool}
	if tool == "screenshot" {
		leaseID := strings.TrimPrefix(session, sessionPrefix)
		path, err := capturePath(a.DataDir, leaseID)
		if err != nil {
			return nil, err
		}
		argv = append(argv, path)
		c.screenshotOut = path
	} else {
		argv, err = a.appendCommandArgs(tool, argv, clean)
		if err != nil {
			return nil, err
		}
	}
	target, err := a.targetByResource(a.resource)
	if err != nil {
		return nil, err
	}
	argv = append(argv, "--session", session)
	argv = append(argv, target.invokeDeviceArgs(tool)...)
	argv = append(argv, "--json", "--daemon-transport", "socket", "--state-dir", a.cfg.StateDir)
	// 模拟器 01-open-settings 把 --timeout 放在 --state-dir 之后（与真机
	// 01 的位置不同，各跟本资源主成功录制）。
	if tool == "open" && a.resource == decl.ResourceAndroidEmu {
		argv = append(argv, "--timeout", androidOpenTimeout)
	}
	c.argv = argv
	return c, nil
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
	return filepath.Join(dir, "screenshot-"+hex.EncodeToString(b[:])+".png"), nil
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
		if len(ps.enum) > 0 && !slicesContains(ps.enum, s) {
			return proto.NewError(proto.BAD_REQUEST, "parameter "+k+" must be one of: "+strings.Join(ps.enum, ", "))
		}
		if ps.check != nil {
			return ps.check(s)
		}
	case "integer":
		var n json.Number
		if err := json.Unmarshal(v, &n); err != nil {
			return proto.NewError(proto.BAD_REQUEST, "parameter "+k+" must be an integer")
		}
		i, err := n.Int64()
		if err != nil {
			return proto.NewError(proto.BAD_REQUEST, "parameter "+k+" must be an integer")
		}
		return checkRange(k, float64(i), ps)
	case "number":
		var f float64
		if err := json.Unmarshal(v, &f); err != nil {
			return proto.NewError(proto.BAD_REQUEST, "parameter "+k+" must be a number")
		}
		return checkRange(k, f, ps)
	case "boolean":
		var b bool
		if err := json.Unmarshal(v, &b); err != nil {
			return proto.NewError(proto.BAD_REQUEST, "parameter "+k+" must be a boolean")
		}
	}
	return nil
}

func checkRange(k string, f float64, ps paramSpec) error {
	if ps.minExclusive != nil && f <= *ps.minExclusive {
		return proto.NewError(proto.BAD_REQUEST, fmt.Sprintf("parameter %s must be greater than %v", k, *ps.minExclusive))
	}
	if ps.maxInclusive != nil && f > *ps.maxInclusive {
		return proto.NewError(proto.BAD_REQUEST, fmt.Sprintf("parameter %s must be at most %v", k, *ps.maxInclusive))
	}
	return nil
}

func slicesContains(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

// mustString/mustNumber 只在 validateParams 之后调用：类型已核验，
// 解析失败按内部错误上抛。
func mustString(v json.RawMessage) string {
	var s string
	if err := json.Unmarshal(v, &s); err != nil {
		panic(proto.NewError(proto.INTERNAL, "validated param is not a string"))
	}
	return s
}

func mustNumber(v json.RawMessage) string {
	var n json.Number
	if err := json.Unmarshal(bytes.TrimSpace(v), &n); err != nil {
		panic(proto.NewError(proto.INTERNAL, "validated param is not a number"))
	}
	if i, err := n.Int64(); err == nil {
		return strconv.FormatInt(i, 10)
	}
	f, err := n.Float64()
	if err != nil {
		panic(proto.NewError(proto.INTERNAL, "validated param is not a number"))
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}

// childEnv 组装子进程环境：固定四个 agent-device 变量，继承节点进程的其余
// 环境但清除继承的 AGENT_DEVICE_*（防止上一环节变量渗入调用）与 CI（固定 1，
// 不随节点进程波动）；ios-device 追加签名变量（iosEnv，录制 env.json 为证），
// 其它资源不注入。HOME/PATH/TMPDIR 按录制白名单继承。
func (a *Adapter) childEnv() []string {
	env := make([]string, 0, len(os.Environ())+6)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "AGENT_DEVICE_") || strings.HasPrefix(kv, "CI=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"AGENT_DEVICE_NO_UPDATE_NOTIFIER=1",
		"CI=1",
		"AGENT_DEVICE_HOME="+a.cfg.StateDir,
		"AGENT_DEVICE_CLAIMS_DIR="+a.cfg.ClaimsDir,
	)
	return append(env, iosEnv(a)...)
}

func (a *Adapter) run(bin string, argv []string) ([]byte, error) {
	if a.execer != nil {
		out, err := a.execer(bin, argv, a.childEnv())
		if err != nil {
			// 注入路径与真进程路径走同一套退出分类，测试看到的映射才一致
			return out, exitError(err, out, 0)
		}
		return out, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), binTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, argv...)
	cmd.Env = a.childEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		return stdout.Bytes(), exitError(err, stdout.Bytes(), stderr.Len())
	}
	return stdout.Bytes(), nil
}

// exitError 把非零退出映射到 proto 错误码（不新增码）。stderr 内容既不进日志
// 也不回给调用方（可能含宿主路径或界面文字），只保留长度。真机录制形状
// （testdata/0.21.37/）与映射：
//
//   - 被信号杀（ExitCode=-1）或 rc=137（录制 44，SIGKILL）→ RESULT_UNKNOWN；
//   - rc=1 + {"success":false,"error":{code,message}} → 失败只带上游
//     code/message（不回传 logPath/diagnosticId/宿主路径，录制 06/14/36）；
//     INVALID_ARGS 是调用方参数问题 → BAD_REQUEST；details.reason=
//     "ref_generation_mismatch"（上游明确说没派发，录制 11）→ STALE；
//     COMMAND_FAILED 且 details.dispatched="unknown"（动作已派发但结果未
//     确认，录制 14/07b）→ RESULT_UNKNOWN；其余 → TOOL_UNAVAILABLE；
//   - rc=1 + stdout 非 JSON 或 envelope 无可用 code → RESULT_UNKNOWN；
//   - 其余退出码（0.21.37 只观察到 0/1/137）→ RESULT_UNKNOWN。
//
// 至多一次：失败不重试。
func exitError(err error, stdout []byte, stderrLen int) error {
	rc := -1
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		rc = exitErr.ExitCode()
	}
	if rc == -1 || rc == 137 {
		return proto.NewError(proto.RESULT_UNKNOWN,
			fmt.Sprintf("agent-device process was killed (rc=%d); at-most-once semantics forbid retry", rc))
	}
	var m map[string]json.RawMessage
	_ = json.Unmarshal(bytes.TrimSpace(stdout), &m)
	if rc == 1 {
		if mapped := mapFailureEnvelope(m); mapped != nil {
			return mapped
		}
	}
	return unknownOutcome(rc, stdout, stderrLen)
}

// unknownOutcome 覆盖 RESULT_UNKNOWN 级形状：非 JSON、envelope 缺 success、
// rc 与 envelope 矛盾的退出侧、以及未观察过的退出码。
func unknownOutcome(rc int, stdout []byte, stderrLen int) error {
	return proto.NewError(proto.RESULT_UNKNOWN,
		fmt.Sprintf("agent-device outcome unknown: rc=%d stdout_bytes=%d stderr_bytes=%d", rc, len(bytes.TrimSpace(stdout)), stderrLen))
}

// mapFailureEnvelope 只认 {"success":false,"error":{"code","message"}} 形状；
// 形状不认识返回 nil 走 RESULT_UNKNOWN。返回给调用方的错误只带上游 code 与
// message，不带 hint/logPath/diagnosticId（宿主路径不外泄）。
func mapFailureEnvelope(m map[string]json.RawMessage) error {
	var success bool
	if json.Unmarshal(m["success"], &success) != nil || success {
		return nil
	}
	var e struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		Details *struct {
			Reason     string `json:"reason"`
			Dispatched string `json:"dispatched"`
		} `json:"details"`
	}
	if json.Unmarshal(m["error"], &e) != nil || e.Code == "" {
		return nil
	}
	// ios-device 签名/信任类失败（03a/71 等形状）先按专用映射，其余走通用规则。
	if mapped := mapIOSDeviceFailure(m["error"]); mapped != nil {
		return mapped
	}
	// COMMAND_FAILED + dispatched:"unknown"（录制 14/07b，带 dispatchedSteps）：
	// 动作可能已派发到设备但结果未确认，调用方不能断言没执行——与被杀进程
	// 同码同形状。unknown 但 code 不是 COMMAND_FAILED 的真实录制
	// （SESSION_NOT_FOUND / APP_NOT_INSTALLED / INVALID_ARGS）是确定没执行的
	// 失败，维持各自原映射；上游明确说没派发（dispatched:"no"，录制 11）不算。
	if e.Details != nil && e.Details.Dispatched == "unknown" && e.Code == "COMMAND_FAILED" {
		msg := "agent-device outcome unknown: dispatched=unknown (" + e.Code
		if e.Message != "" {
			msg += ": " + e.Message
		}
		return proto.NewError(proto.RESULT_UNKNOWN, msg+")")
	}
	code := proto.TOOL_UNAVAILABLE
	if e.Code == "INVALID_ARGS" {
		code = proto.BAD_REQUEST
	}
	msg := "agent-device " + e.Code
	if e.Message != "" {
		msg += ": " + e.Message
	}
	if e.Details != nil && e.Details.Reason == "ref_generation_mismatch" {
		code = proto.STALE
		msg += "；界面已变化，请重新 snapshot"
	}
	return proto.NewError(code, msg)
}

// envelope 处理成功退出（exit 0）的 stdout：必须是 {"success":true,...} 形状
// 并原样返回（finish 按声明把 data.path 换成文件 ID）。rc=0 但 success:false
// 是矛盾形状（录制里不存在）→ RESULT_UNKNOWN。screenshot 调用核实上游把
// 截图写到了节点分配的路径（防止上游输出把节点导向任意本机文件）且文件非空。
// open 的 stderr（Metro 提示，录制 01）不影响成功判定，此处根本不看 stderr。
func (a *Adapter) envelope(c *call, out []byte) ([]byte, error) {
	trimmed := bytes.TrimSpace(out)
	var m map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &m); err != nil || m == nil {
		return nil, proto.NewError(proto.RESULT_UNKNOWN,
			fmt.Sprintf("agent-device output is not a JSON object (stdout_bytes=%d)", len(out)))
	}
	var success bool
	if json.Unmarshal(m["success"], &success) != nil {
		return nil, proto.NewError(proto.RESULT_UNKNOWN, "agent-device envelope has no success field")
	}
	if !success {
		return nil, proto.NewError(proto.RESULT_UNKNOWN, "agent-device exit=0 but envelope reports failure; outcome unknown")
	}
	if c.screenshotOut != "" {
		if err := verifyScreenshot(m, c.screenshotOut); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// verifyScreenshot 核实上游把截图写到了节点给的路径：结果 data.path 与注入
// 值不一致（录制 13 的形状：data.path 与 argv 传入路径逐字一致）、文件缺失
// 或为空，都按工具不可用报错。
func verifyScreenshot(m map[string]json.RawMessage, want string) error {
	var data struct {
		Path string `json:"path"`
	}
	if json.Unmarshal(m["data"], &data) != nil || data.Path == "" {
		return proto.NewError(proto.TOOL_UNAVAILABLE, "agent-device screenshot result has no path")
	}
	if data.Path != want {
		return proto.NewError(proto.TOOL_UNAVAILABLE, "agent-device screenshot path does not match the node-provided path")
	}
	st, err := os.Stat(want)
	if err != nil {
		return proto.NewError(proto.TOOL_UNAVAILABLE, "agent-device screenshot file is missing")
	}
	if st.Size() == 0 {
		return proto.NewError(proto.TOOL_UNAVAILABLE, "agent-device screenshot file is empty")
	}
	return nil
}

// CleanupSession 实现节点回收序列的适配器清理：先对 aru-<租约ID> 发一次 plain
// close（至多一次，无重试），再核验 device status 与 device status --stale 两个
// 视图。仅 android-phone 首轮仍见本 session claim 时，按 0.21.37 真机录制接管
// 一次再 close 并复核；其他 target 残留直接交给回收引擎隔离。close 的结果只是
// 线索，claim store 后置状态定结论；不调 daemon stop 或 release --stale。
func (a *Adapter) CleanupSession(leaseID, resource string) error {
	target, err := a.targetByResource(resource)
	if err != nil {
		return err
	}
	if leaseID == "" {
		return proto.NewError(proto.BAD_REQUEST, "lease id required for agentdevice session cleanup")
	}
	session := sessionPrefix + leaseID
	a.forgetSession(session)
	argv := []string{"close", "--session", session}
	argv = append(argv, target.deviceArgs()...)
	argv = append(argv, "--json", "--daemon-transport", "socket", "--state-dir", a.cfg.StateDir)
	out, runErr := a.run(a.cfg.Bin, argv)
	if runErr != nil {
		// 被信号杀 / 非 JSON / 未观察过的形状 → RESULT_UNKNOWN，不确定即上抛；
		// 可解析的失败 envelope（SESSION_NOT_FOUND / COMMAND_FAILED 等）只是线索，
		// 不经错误码排除：COMMAND_FAILED + dispatched:"unknown"（录制 14 形状）
		// 虽然也映射 RESULT_UNKNOWN，但信封可解析、仍算线索；能否解析以
		// mapFailureEnvelope 认不认识为准。
		var pe *proto.Error
		var m map[string]json.RawMessage
		_ = json.Unmarshal(bytes.TrimSpace(out), &m)
		if !errors.As(runErr, &pe) || (pe.Code == proto.RESULT_UNKNOWN && mapFailureEnvelope(m) == nil) {
			return runErr
		}
	} else if !jsonEnvelope(out) {
		return proto.NewError(proto.INTERNAL,
			fmt.Sprintf("agent-device close output is not a parsable envelope (stdout_bytes=%d)", len(out)))
	}
	remains, detail, err := a.cleanupClaimRemains(target, session)
	if err != nil {
		return err
	}
	if !remains {
		return nil
	}
	// 只有 android-phone 有 0.21.37 真机无 App open 的录制；ios-sim 与
	// android-emu 没有该 target 的接管证据，claim 残留仍直接隔离。
	if target.Resource != decl.ResourceAndroidPhone {
		return cleanupClaimRemainsError(detail)
	}
	claimDetail := detail
	if err := a.takeoverCleanupClaim(target, session, claimDetail); err != nil {
		return err
	}
	remains, detail, err = a.cleanupClaimRemains(target, session)
	if err != nil {
		return fmt.Errorf("agentdevice-cleanup-takeover-failed: verify after takeover: %s: %w", cleanupClaimRemainsMessage(claimDetail), err)
	}
	if remains {
		return proto.NewError(proto.TOOL_UNAVAILABLE,
			"agentdevice-cleanup-takeover-failed: verify after takeover: "+cleanupClaimRemainsMessage(detail))
	}
	return nil
}

// claimSessions 解析一个 claim 视图，返回全部 owner session。输出不可解析
// （非 JSON、success:false、缺 data.claims）或某条 claim 的 owner.session
// 缺失/非字符串（归属不明）都返回错误——判据必须两态分明，「查不到」与
// 「值不同」不能混在一起。
func (a *Adapter) targetByResource(resource string) (Target, error) {
	for _, t := range a.cfg.Targets {
		if t.Resource == resource {
			return t, nil
		}
	}
	return Target{}, proto.NewError(proto.BAD_REQUEST, "unknown agentdevice resource "+resource)
}

func (a *Adapter) claimSessions(target Target, stale bool) ([]string, error) {
	argv := []string{"device", "status"}
	if stale {
		argv = append(argv, "--stale")
	}
	argv = append(argv, target.statusDeviceArgs()...)
	argv = append(argv, "--json")
	out, err := a.run(a.cfg.Bin, argv)
	if err != nil {
		return nil, err
	}
	var m struct {
		Success *bool `json:"success"`
		Data    *struct {
			Claims []json.RawMessage `json:"claims"`
		} `json:"data"`
	}
	if json.Unmarshal(bytes.TrimSpace(out), &m) != nil || m.Success == nil ||
		!*m.Success || m.Data == nil || m.Data.Claims == nil {
		return nil, proto.NewError(proto.INTERNAL,
			"agent-device device status output is not a parsable claims view (stale="+strconv.FormatBool(stale)+")")
	}
	sessions := make([]string, 0, len(m.Data.Claims))
	for i, raw := range m.Data.Claims {
		var c struct {
			Owner *struct {
				Session string `json:"session"`
			} `json:"owner"`
		}
		if json.Unmarshal(raw, &c) != nil || c.Owner == nil || c.Owner.Session == "" {
			return nil, proto.NewError(proto.INTERNAL,
				fmt.Sprintf("agent-device device status claim %d has no parsable owner session (stale=%v)", i, stale))
		}
		sessions = append(sessions, c.Owner.Session)
	}
	return sessions, nil
}

// jsonEnvelope 报告输出是否可解析为 {"success":bool,...} envelope（两种极性
// 都算，close 的结论只当线索）。
func jsonEnvelope(out []byte) bool {
	var m struct {
		Success *bool `json:"success"`
	}
	return json.Unmarshal(bytes.TrimSpace(out), &m) == nil && m.Success != nil
}

func parseObject(params []byte) (map[string]json.RawMessage, error) {
	raw := map[string]json.RawMessage{}
	params = bytes.TrimSpace(params)
	if len(params) == 0 || bytes.Equal(params, []byte("null")) {
		return raw, nil
	}
	if err := json.Unmarshal(params, &raw); err != nil {
		return nil, proto.NewError(proto.BAD_REQUEST, "agentdevice params must be an object")
	}
	return raw, nil
}
