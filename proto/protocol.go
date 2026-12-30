package proto

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log"
)

const (
	ProtocolVersion = "6"
	MaxWSMessage    = 16 << 20

	DeviceOnline          = "online"
	DeviceOffline         = "offline"
	DeviceVersionMismatch = "version_mismatch"

	CallRunning   = "RUNNING"
	CallSucceeded = "SUCCEEDED"
	CallFailed    = "FAILED"
	CallUnknown   = RESULT_UNKNOWN

	KindAdmin = "admin"
	KindAgent = "agent"
	KindNode  = "node"
)

type AdapterDecl struct {
	Name     string
	Resource string
	Actions  []ActionDecl
}

type ActionDecl struct {
	Name string
	// Description 面向调用方（Agent），经 device_tools 下发：一句话说明动作
	// 做什么，以及在 ARU 下与上游原生用法的差异（节点注入的字段、文件引用
	// 格式、必须回读确认等）。只影响展示，不参与放行与执行判定。
	Description string `json:"description,omitempty"`
	Capability  string
	InputSchema map[string]any
	// Abortable 声明回收时可通过 close_session 中止且不再产生副作用的动作
	// （设计：可中止列表只收实测过「回收后不再产生副作用」的动作）。
	Abortable bool `json:"abortable,omitempty"`
	// AuditPlainFields 是允许明文写入审计的顶层字段白名单。
	// 未列出的顶层字段一律存 HMAC；嵌套值整字段处理、不递归。
	AuditPlainFields []string `json:"audit_plain_fields,omitempty"`
	// FileFields 声明该动作的文件输入/输出字段，定义见 proto/file.go；
	// 零值表示动作不涉及文件通道。
	FileFields FileFieldDecl
}

// ObjectSchema builds a JSON Schema object for an adapter action's caller parameters.
func ObjectSchema(properties map[string]any, required []string, additionalProperties bool) map[string]any {
	schema := map[string]any{"type": "object", "properties": properties, "additionalProperties": additionalProperties}
	if len(required) > 0 {
		schema["required"] = required
	}
	return schema
}

type LeaseWire struct {
	ID     string `json:"id"`
	Device string `json:"device"`
	// Seq increases within a device session; the node discards stale updates.
	Seq       int64    `json:"seq"`
	Resources []string `json:"resources,omitempty"`
	Holder    string   `json:"holder,omitempty"`
	// RemainingMillis is rounded down by the gateway and must be positive for a grant.
	RemainingMillis int64 `json:"remaining_millis,omitempty"`
}

// AbortedResult 随 reclaim_result 上报回收中止分支的调用终态：经
// close_session 中止的调用真实以 FAILED 结束。不能复用 Status——
// reclaim_result 的 Status 是回收结果（ok/quarantined/draining），
// 不是调用状态；专用字段让 aru call result 和回收证据看到真实 FAILED，
// 而不是等单独的 call_result 丢失后被 ResultExpired 通道定成 LOST。
type AbortedResult struct {
	DispatchIDs []string `json:"dispatch_ids"`
	Status      string   `json:"status"`
}

// ReclaimStuckCall identifies a node call still running when reclaim quarantines its resource.
// Parameters are deliberately excluded from reclaim evidence.
type ReclaimStuckCall struct {
	DispatchID string `json:"dispatch_id"`
	Resource   string `json:"resource"`
	Tool       string `json:"tool"`
	StartedAt  int64  `json:"started_at"`
}

type WSMessage struct {
	Type             string            `json:"type"`
	ProtocolVersion  string            `json:"protocol_version,omitempty"`
	Device           string            `json:"device,omitempty"`
	BootID           string            `json:"boot_id,omitempty"`
	ResourceAdapters map[string]string `json:"resource_adapters,omitempty"`
	Reason           string            `json:"reason,omitempty"`
	GatewayVersion   string            `json:"gateway_version,omitempty"`
	NodeVersion      string            `json:"node_version,omitempty"`
	CallID           string            `json:"call_id,omitempty"`
	DispatchID       string            `json:"dispatch_id,omitempty"`
	LeaseID          string            `json:"lease_id,omitempty"`
	Resource         string            `json:"resource,omitempty"`
	Tool             string            `json:"tool,omitempty"`
	Params           json.RawMessage   `json:"params,omitempty"`
	Status           string            `json:"status,omitempty"`
	Result           json.RawMessage   `json:"result,omitempty"`
	Error            string            `json:"error,omitempty"`
	Lease            *LeaseWire        `json:"lease,omitempty"`
	Op               string            `json:"op,omitempty"`
	Resources        []string          `json:"resources,omitempty"`
	LeaseResources   []string          `json:"lease_resources,omitempty"`
	FailedResources  []string          `json:"failed_resources,omitempty"`
	// ResourceVerdicts is required on terminal reclaim results (not BUSY replies).
	ResourceVerdicts []ResourceVerdict `json:"resource_verdicts,omitempty"`
	// ResourceReadiness 是设备状态帧上的逐资源就绪；网关只在 available 与
	// tool_unavailable 之间切换，不碰 quarantined / draining / leased。
	ResourceReadiness []ResourceReadiness `json:"resource_readiness,omitempty"`
	ResultExpired     bool                `json:"result_expired,omitempty"`
	// AbortedResult 是回收中止分支的调用终态上报（仅 reclaim_result 携带）。
	AbortedResult *AbortedResult `json:"aborted_result,omitempty"`
	// ReclaimStuckCalls 是回收失败时节点仍在运行的调用身份，不含工具参数。
	ReclaimStuckCalls []ReclaimStuckCall `json:"reclaim_stuck_calls,omitempty"`
	// ReclaimID 是网关下发的回收操作身份，节点原样回显；不占用 DispatchID。
	ReclaimID string `json:"reclaim_id,omitempty"`
	// A duplicate of a still-running reclaim replies BUSY and identifies the
	// original round, whose terminal result will keep its original ReclaimID.
	ErrorCode         string `json:"error_code,omitempty"`
	PreviousReclaimID string `json:"previous_reclaim_id,omitempty"`
	// LeaseEnded 由网关随 reclaim_clear 声明目标租约已结束（已归还/过期/回收，
	// released_at 非空）：节点据此补完原回收剩余步骤（终止归属进程、删除租约
	// 目录）。false 时节点绝不删目录——租约可能仍有活跃资源。归属判定在网关，
	// 节点不凭本地状态猜。
	LeaseEnded bool `json:"lease_ended,omitempty"`
	// OriginalReason is diagnostic context. Recovery relies on persisted reclaim
	// state and returned dispatch proof, not on free-text reason matching.
	OriginalReason string `json:"original_reason,omitempty"`
	// ReturnedDispatchIDs 是 reclaim_healed 必填的已返回调用集合；空集合编码为 []，不能省略。
	ReturnedDispatchIDs *[]string `json:"returned_dispatch_ids,omitempty"`
	// AdapterDigests is required in hello and keyed by the advertised resources.
	AdapterDigests map[string]string `json:"adapter_digests,omitzero"`
	// InflightDispatchIDs 是 hello 必填的数组（空集发 []，而非 null）。
	// 包含已接收但尚未完成的调用，以及 outbox 中尚未收到 ack 的结果。
	InflightDispatchIDs []string `json:"inflight_dispatch_ids,omitzero"`
}

const (
	WSLeaseUpdate   = "lease_update"
	WSReclaim       = "reclaim"
	WSReclaimClear  = "reclaim_clear"
	WSReclaimResult = "reclaim_result"
	WSReclaimHealed = "reclaim_healed"
	WSCallResult    = "call_result"
	// WSCallResultAck 确认 dispatch_id 对应的调用已持久化为终态。
	WSCallResultAck = "call_result_ack"
	// WSCallCancel 由网关推给节点：终止该 dispatch_id 的调用进程树
	// （aru call cancel / MCP call_cancel）。不影响租约。（D2）
	WSCallCancel = "call_cancel"
	// WSResourceLost 由节点上报资源丢失（#11 WebBridge 会话丢失）。
	WSResourceLost = "resource_lost"

	ReclaimExpired      = "expired"
	ReclaimRelease      = "release"
	ReclaimRevoke       = "revoke"
	ReclaimRestart      = "restart"
	ReclaimResourceLost = "resource_lost"
	ReclaimRevalidate   = "revalidate"
	ReclaimSelfHeal     = "self_heal"

	ReclaimOK         = "ok"
	ReclaimQuarantine = "quarantined"
	ReclaimDraining   = "draining"

	CleanProven  = "proven"
	CleanUnknown = "unknown"

	ReclaimStepInflight       = "inflight"
	ReclaimStepProcs          = "procs"
	ReclaimStepAdapterCleanup = "adapter_cleanup"
	ReclaimStepLeaseDir       = "lease_dir"
	ReclaimStepHealth         = "health"
)

// ResourceVerdict 是节点对单个回收资源的判定。Clean 为 proven 或 unknown；
// FailedStep 为 inflight / procs / adapter_cleanup / lease_dir / health / 空。
type ResourceVerdict struct {
	Resource      string `json:"resource"`
	Clean         string `json:"clean"`
	FailedStep    string `json:"failed_step,omitempty"`
	Ready         bool   `json:"ready"`
	Reason        string `json:"reason,omitempty"`
	Seq           int64  `json:"seq"`
	ActorPossible bool   `json:"actor_possible"`
}

func (v *ResourceVerdict) UnmarshalJSON(data []byte) error {
	type verdict ResourceVerdict
	wire := struct {
		*verdict
		ActorPossible *bool `json:"actor_possible"`
	}{verdict: (*verdict)(v)}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.ActorPossible == nil {
		return NewError(BAD_REQUEST, "reclaim_result requires actor_possible")
	}
	v.ActorPossible = *wire.ActorPossible
	return nil
}

// ResourceReadiness 是节点周期上报的单资源就绪。Seq 与回收判定共用代际，
// 迟到的旧帧不得覆盖较新的回收结果。
type ResourceReadiness struct {
	Resource string `json:"resource"`
	Ready    bool   `json:"ready"`
	Reason   string `json:"reason,omitempty"`
	Seq      int64  `json:"seq,omitempty"`
}

func NewID(prefix string) (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(b[:]), nil
}

func Log(callID, leaseID, device, msg string) {
	if callID == "" {
		callID = "-"
	}
	if leaseID == "" {
		leaseID = "-"
	}
	if device == "" {
		device = "-"
	}
	log.Printf("call_id=%s lease_id=%s device=%s %s", callID, leaseID, device, msg)
}
