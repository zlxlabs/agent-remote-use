package gateway

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func heldResource(l *lease.Lease, resource string) bool {
	for _, name := range lease.ActiveResources(l) {
		if name == resource {
			return true
		}
	}
	return false
}

type callResponse struct {
	CallID string          `json:"call_id"`
	Status string          `json:"status"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
	// ResultFile 与 ResultError 只在 result_file 引用不展开时出现：
	// ResultFile 是被引用的文件 ID，ResultError 是原因（too_large，或
	// 文件丢失/读失败的错误码字面量 NOT_FOUND / INTERNAL）。调用状态
	// 始终来自行上的真实终态，不因结果交付问题改写。
	ResultFile  string `json:"result_file,omitempty"`
	ResultError string `json:"result_error,omitempty"`
	CancelSent  *bool  `json:"cancel_sent,omitempty"`
}

// fingerprintVersion 是请求身份哈希的版本前缀：v2 起身份是对原始 params
// 的带密钥 HMAC（#50）；无前缀的旧行存的是打码后参数的无密钥指纹，无法
// 离线重算原请求身份，重放明确报 legacy fingerprint 冲突（结果仍可经
// call result 读取）。只加前缀不加列、不迁移。
const fingerprintVersion = "v2:"

// callFingerprint 计算「同一请求」的稳定身份：用持久审计密钥对长度分隔的
// lease/resource/tool/原始 params 字节做 HMAC-SHA256。身份是请求本身的属性，
// 与设备声明怎么打码无关（#50）——打码只决定落库的 calls.params。保持
// 现有字节等价规则，不做 JSON 规范化。
func callFingerprint(key []byte, leaseID, resource, tool string, params []byte) string {
	mac := hmac.New(sha256.New, key)
	for _, field := range [][]byte{[]byte(leaseID), []byte(resource), []byte(tool), params} {
		var length [8]byte
		binary.BigEndian.PutUint64(length[:], uint64(len(field)))
		_, _ = mac.Write(length[:])
		_, _ = mac.Write(field)
	}
	return fingerprintVersion + hex.EncodeToString(mac.Sum(nil))
}

// callRelookupPause 是测试暂停点：首次 call_id 查询未命中之后、持锁二次
// 查询之前。参数是首次查询的结果（未命中时为 nil）。默认 nil，不改变生产行为。
var callRelookupPauseMu sync.Mutex
var callRelookupPause func(*callRow)

// 测试暂停点：调用或续期提交后、租约推送之前。
var callPushPauseMu sync.Mutex
var callPushPause func()

func pauseLeasePushForTest() {
	callPushPauseMu.Lock()
	pause := callPushPause
	callPushPauseMu.Unlock()
	if pause != nil {
		pause()
	}
}

func (g *Gateway) replayCall(existing *callRow, leaseID, resource, tool string, params json.RawMessage) (*callResponse, error) {
	// 重放只对请求身份与已存身份（#50）：不再为去重调用 auditParams——
	// 打码规则来自内存里的设备声明，重启后到节点 hello 前为空，用它算
	// 身份会让同一请求在重启窗口误报 CALL_ID_CONFLICT。身份相同直接
	// 返回已有状态，不查当前设备声明、不再下发（至多一次）。
	if !strings.HasPrefix(existing.ParamsHash, fingerprintVersion) {
		return nil, proto.NewError(proto.CALL_ID_CONFLICT, "legacy fingerprint, use call result")
	}
	if existing.ParamsHash != callFingerprint(g.auditSecretKey(), leaseID, resource, tool, params) {
		return nil, proto.NewError(proto.CALL_ID_CONFLICT, "same call_id with different request")
	}
	return g.projectCallResponse(existing, nil)
}

// replayAuthorizedCall 是重放的唯一出口：先校验租约句柄，再按已存身份返回
// 终态。锁外首次命中与持锁二次命中都走这里，避免只在一条路径上校验。
func (g *Gateway) replayAuthorizedCall(l *lease.Lease, id *identity, secret string, existing *callRow, leaseID, resource, tool string, params json.RawMessage) (*callResponse, error) {
	if err := authorizeLeaseHandle(l, id, secret); err != nil {
		return nil, err
	}
	return g.replayCall(existing, leaseID, resource, tool, params)
}

var addressableCallID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)

// dispatchCall 下发一次调用：先校验租约句柄与已存在的调用 ID，再校验设备声明、
// 能力与文件字段，随后锁内复核租约、写去重行、推租约并下发节点。waitResult=false
// 时下发后立即返回 RUNNING
// （MCP device_exec 长调用：Agent 用 call result 轮询，MCP 进程内部续租）。
func (g *Gateway) dispatchCall(ctx context.Context, id *identity, waitResult bool, callID, leaseHandle, resource, tool string, params json.RawMessage) (*callResponse, error) {
	if params == nil {
		params = json.RawMessage("null")
	}
	leaseID, secret, err := parseLeaseHandle(leaseHandle)
	if err != nil {
		return nil, err
	}
	// 重放同样必须出示句柄（句柄是调用租约的持有凭证）。锁外首次命中与
	// 持锁二次命中都走 replayAuthorizedCall。新调用保持主干错误优先级：
	// 声明与能力闸先于持有者校验。
	l, err := g.getLease(leaseID)
	if err != nil {
		return nil, err
	}
	existing, err := g.getCall(id.tokenID, callID)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		// 重放返回已存终态，不下发：不重查声明与能力（主干语义）。
		return g.replayAuthorizedCall(l, id, secret, existing, leaseID, resource, tool, params)
	}
	device := l.Device
	if !g.knownAction(device, resource, tool) {
		return nil, proto.NewError(proto.BAD_REQUEST, "unknown tool: "+tool+" is not declared for resource "+resource+"; use device_tools to list available actions and parameters")
	}
	if err := g.checkCapability(id, device, resource, tool); err != nil {
		return nil, err
	}
	if err := g.checkFileRefs(id, device, resource, tool, params); err != nil {
		return nil, err
	}
	// 审计打码只影响落库（calls.params 是审计存储）；下发 WS 与请求身份
	// 都用原 params：身份是对原始 params 的带密钥 HMAC（#50），不随设备
	// 声明的打码规则变化，重启后声明未恢复也能离线判重。
	auditParams, err := g.auditParams(device, resource, tool, params)
	if err != nil {
		return nil, err
	}
	fingerprint := callFingerprint(g.auditSecretKey(), leaseID, resource, tool, params)

	// 测试暂停点在加锁之前：另一个请求可以先插入，本请求再持锁二次命中。
	// nil 时直接继续，生产路径不暂停。
	callRelookupPauseMu.Lock()
	relookupPause := callRelookupPause
	callRelookupPauseMu.Unlock()
	if relookupPause != nil {
		relookupPause(existing)
	}

	g.mu.Lock()
	existing, err = g.getCall(id.tokenID, callID)
	if err != nil {
		g.mu.Unlock()
		return nil, err
	}
	if existing != nil {
		g.mu.Unlock()
		return g.replayAuthorizedCall(l, id, secret, existing, leaseID, resource, tool, params)
	}

	// call-id-unaddressable: 旧编号先按原规则重放，新编号必须能作为 URL 单段寻址。
	if !addressableCallID.MatchString(callID) {
		g.mu.Unlock()
		return nil, proto.NewError(proto.BAD_REQUEST, "call-id-unaddressable: call_id must start with an ASCII letter or digit, followed by ASCII letters, digits, ., _, :, or -; maximum length 128")
	}

	// 锁内复核租约仍存在且授权仍成立（release/到期与并发调用的窗口）：
	// 持锁后重读租约，句柄校验、Renew、设备禁用检查全部用这次新读到的
	// 副本；锁外那次读取只用于重放判定与声明/能力闸的 device 取值。
	l, err = g.getLease(leaseID)
	if err != nil {
		g.mu.Unlock()
		return nil, err
	}
	if err := authorizeLeaseHandle(l, id, secret); err != nil {
		g.mu.Unlock()
		return nil, err
	}
	now := g.clock.Now().UTC()
	// 先做租约校验（不落库）：过期/待回收的租约返回 LEASE_EXPIRED，
	// 不受节点是否在线影响。
	renewed, err := lease.Renew(now, l, 0)
	if err != nil {
		if proto.Is(err, proto.LEASE_EXPIRED) {
			g.markExpiredLocked(now, l)
		}
		g.mu.Unlock()
		return nil, err
	}
	if !heldResource(renewed, resource) {
		g.mu.Unlock()
		return nil, proto.NewError(proto.BAD_REQUEST, "resource does not match lease")
	}
	var disabled bool
	if err := g.db.QueryRow(`SELECT COALESCE(MAX(disabled), 0) = 1 FROM devices WHERE name = ?`, l.Device).Scan(&disabled); err != nil {
		g.mu.Unlock()
		return nil, err
	}
	if disabled {
		g.mu.Unlock()
		return nil, proto.NewError(proto.DEVICE_UNAVAILABLE, "device "+l.Device+" is "+proto.DeviceDisabled)
	}
	// 节点在线才继续：节点离线返回 DEVICE_UNAVAILABLE，不写调用行、
	// 不续期（调用即续期只在确认节点在线、调用真正下发时落库）。
	sess := g.conns[l.Device]
	if sess == nil {
		g.mu.Unlock()
		return nil, proto.NewError(proto.DEVICE_UNAVAILABLE, "node not connected")
	}

	dispatchID, err := proto.NewID("d_")
	if err != nil {
		g.mu.Unlock()
		return nil, err
	}
	row := callRow{
		TokenID:    id.tokenID,
		CallID:     callID,
		DispatchID: dispatchID,
		ParamsHash: fingerprint,
		LeaseID:    leaseID,
		Device:     renewed.Device,
		Resource:   resource,
		Tool:       tool,
		Params:     auditParams,
		Status:     proto.CallRunning,
	}
	if err := g.insertCall(row); err != nil {
		g.mu.Unlock()
		return nil, err
	}
	// 每次工具调用都算续期：更新到期时间并把新剩余秒数推给节点。
	if err := g.updateLeaseTimes(renewed); err != nil {
		g.mu.Unlock()
		return nil, err
	}
	var ch chan proto.WSMessage
	if waitResult {
		ch = g.watchCallLocked(dispatchID)
		defer g.unwatchCall(dispatchID)
	}
	g.mu.Unlock()

	pauseLeasePushForTest()
	proto.Log(callID, leaseID, renewed.Device, "call accepted")
	g.pushLeaseTo(sess, renewed.ID)

	msg := proto.WSMessage{
		Type:       "call",
		CallID:     callID,
		DispatchID: dispatchID,
		LeaseID:    leaseID,
		Device:     renewed.Device,
		Resource:   resource,
		Tool:       tool,
		Params:     params,
	}
	if !waitResult {
		if err := sess.write(msg); err != nil {
			return g.markCallUnknown(id.tokenID, callID)
		}
		return &callResponse{CallID: callID, Status: proto.CallRunning}, nil
	}
	if err := sess.write(msg); err != nil {
		return g.abandonCall(dispatchID, id.tokenID, callID, ch)
	}
	timeout, err := g.callTimeoutFor(renewed.Device, resource, tool)
	if err != nil {
		return nil, err
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case result := <-ch:
		return g.finishCall(id.tokenID, callID, result)
	case <-timer.C:
		return g.abandonCall(dispatchID, id.tokenID, callID, ch)
	case <-ctx.Done():
		return g.abandonCall(dispatchID, id.tokenID, callID, ch)
	}
}

func (g *Gateway) watchCallLocked(dispatchID string) chan proto.WSMessage {
	if g.callWaiters == nil {
		g.callWaiters = make(map[string]chan proto.WSMessage)
	}
	ch := make(chan proto.WSMessage, 1)
	g.callWaiters[dispatchID] = ch
	if g.callWatched != nil {
		g.callWatched <- dispatchID
	}
	return ch
}

func (g *Gateway) unwatchCall(dispatchID string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.callWaiters, dispatchID)
}

// deliverCallLocked 与 unwatchCall 共用 g.mu。找到等待者之后，原始帧入
// 缓冲通道前不能让等待者离开；大 PARTIAL 无法从库恢复正文。
func (g *Gateway) deliverCallLocked(msg proto.WSMessage) {
	ch := g.callWaiters[msg.DispatchID]
	if ch == nil {
		return
	}
	if g.beforeResultSend != nil {
		g.beforeResultSend()
	}
	ch <- msg // 条件迁移保证每个 dispatch 最多交付一次终态。
}

// abandonCall 先摘除等待者，再读缓冲通道。若结果已先取得同一把锁，
// 原始帧已在通道内；若摘除先完成，后续查询仍可读到落库的终态和原因。
func (g *Gateway) abandonCall(dispatchID, tokenID, callID string, ch chan proto.WSMessage) (*callResponse, error) {
	g.unwatchCall(dispatchID)
	select {
	case result := <-ch:
		return g.finishCall(tokenID, callID, result)
	default:
		return g.markCallUnknown(tokenID, callID)
	}
}

func (g *Gateway) markCallUnknown(tokenID, callID string) (*callResponse, error) {
	if _, err := transitionCalls(g.db, proto.CallUnknown, "", proto.CallUnknown, []string{proto.CallRunning},
		`token_id = ? AND call_id = ?`, tokenID, callID); err != nil {
		return nil, err
	}
	return g.finishCall(tokenID, callID, proto.WSMessage{})
}

// finishCall 从已提交的行读取终态。唯一不从库读取的正文是交付给
// 正在等待的请求的大 PARTIAL；没有原始帧的查询只能看到已保存的原因。
func (g *Gateway) finishCall(tokenID, callID string, result proto.WSMessage) (*callResponse, error) {
	resp, err := g.projectCallResponse(g.getCall(tokenID, callID))
	if err != nil {
		return nil, err
	}
	if resp.Status == proto.PARTIAL && resp.Result == nil &&
		result.Status == proto.PARTIAL && len(result.Result) > proto.ResultFileThreshold {
		resp.Result = result.Result
	}
	return resp, nil
}

// projectCallResponse 将查询结果投影成统一的调用响应。重复提交、结果查询
// 和幂等取消只能看到持久化数据；首次响应以此为基础。
func (g *Gateway) projectCallResponse(c *callRow, err error) (*callResponse, error) {
	if err != nil {
		return nil, err
	}
	if c == nil {
		return nil, proto.NewError(proto.NO_MATCH, "call not found")
	}
	resp := &callResponse{CallID: c.CallID, Status: c.Status}
	if c.Err.Valid {
		resp.Error = c.Err.String
	}
	if !c.Result.Valid || c.Result.String == "" {
		return resp, nil
	}
	user, err := g.tokenUser(c.TokenID)
	if err != nil {
		return nil, err
	}
	result, fileID, reason, err := g.expandCallResult(c, user, json.RawMessage(c.Result.String))
	if err != nil {
		return nil, err
	}
	resp.Result = result
	resp.ResultFile = fileID
	resp.ResultError = reason
	return resp, nil
}
