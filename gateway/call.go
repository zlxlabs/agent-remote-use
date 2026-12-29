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

func (g *Gateway) replayAuthorizedCall(ctx context.Context, wait time.Duration, l *lease.Lease, id *identity, secret string, existing *callRow, leaseID, resource, tool string, params json.RawMessage) (*callResponse, error) {
	if err := authorizeLeaseHandle(l, id, secret); err != nil {
		return nil, err
	}
	// Replay compares the original request identity without redispatching or consulting
	// the node's current declarations, which may be unavailable after restart.
	if !strings.HasPrefix(existing.ParamsHash, fingerprintVersion) {
		return nil, proto.NewError(proto.CALL_ID_CONFLICT, "legacy fingerprint, use call result")
	}
	if existing.ParamsHash != callFingerprint(g.auditSecretKey(), leaseID, resource, tool, params) {
		return nil, proto.NewError(proto.CALL_ID_CONFLICT, "same call_id with different request")
	}
	return g.observeCall(ctx, existing, wait)
}

var addressableCallID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)

// waitForExecution preserves the legacy synchronous POST when wait_ms is omitted.
const waitForExecution time.Duration = -1

func (g *Gateway) executionTimeout(device, resource, tool string, params json.RawMessage) (time.Duration, error) {
	timeout, err := g.callTimeoutFor(device, resource, tool)
	if err != nil || g.capabilityOf(device, resource, tool) != "exec" {
		return timeout, err
	}
	var p struct {
		TimeoutSeconds int64 `json:"timeout_seconds"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return 0, proto.NewError(proto.BAD_REQUEST, "exec timeout_seconds must be an integer")
	}
	if p.TimeoutSeconds > int64(proto.MaxCallTimeout/time.Second) {
		return 0, proto.NewError(proto.BAD_REQUEST, "exec timeout exceeds the 30 minute limit")
	}
	if p.TimeoutSeconds > 0 {
		timeout = time.Duration(p.TimeoutSeconds) * time.Second
	}
	return timeout + proto.FileFetchTimeout + proto.CallCompletionGrace, nil
}

func (g *Gateway) dispatchCall(ctx context.Context, id *identity, wait time.Duration, callID, leaseHandle, resource, tool string, params json.RawMessage) (*callResponse, error) {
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
		return g.replayAuthorizedCall(ctx, wait, l, id, secret, existing, leaseID, resource, tool, params)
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
	timeout, err := g.executionTimeout(device, resource, tool, params)
	if err != nil {
		return nil, err
	}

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
		return g.replayAuthorizedCall(ctx, wait, l, id, secret, existing, leaseID, resource, tool, params)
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
	if expiry := now.Add(timeout); expiry.After(renewed.ExpiresAt) {
		renewed.ExpiresAt = expiry
		if cap := renewed.CreatedAt.Add(lease.HardCap); cap.Before(expiry) {
			renewed.ExpiresAt = cap
		}
	}
	if err := g.persistDispatch(row, renewed); err != nil {
		g.mu.Unlock()
		return nil, err
	}
	tracking := g.callWatchLocked(dispatchID)
	tracking.timer = time.AfterFunc(timeout, func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.callWaiters[dispatchID] != tracking {
			return
		}
		err := g.markCallUnknownLocked(row.TokenID, callID)
		g.completeCallWatchLocked(dispatchID, proto.WSMessage{}, err)
		if err != nil {
			proto.Log(callID, leaseID, device, "call hard timeout: "+err.Error())
		}
	})
	var watch *callWatch
	if wait != 0 {
		watch = g.watchCallLocked(dispatchID, true)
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
	if err := sess.write(msg); err != nil {
		if watch == nil {
			return g.markCallUnknown(row.TokenID, callID)
		}
		g.mu.Lock()
		err = g.markCallUnknownLocked(row.TokenID, callID)
		g.completeCallWatchLocked(dispatchID, proto.WSMessage{}, err)
		g.mu.Unlock()
		return g.abandonCall(dispatchID, row.TokenID, callID, watch, true)
	}
	if watch == nil {
		return &callResponse{CallID: callID, Status: proto.CallRunning}, nil
	}
	return g.waitCall(ctx, &row, watch, wait, true)
}

// callWatch broadcasts completion while reserving an unpersisted PARTIAL for
// the original POST only. The execution timer outlives any HTTP waiter.
type callWatch struct {
	done     chan struct{}
	waiters  int
	original bool
	result   proto.WSMessage
	err      error
	timer    *time.Timer
}

func (g *Gateway) callWatchLocked(dispatchID string) *callWatch {
	if g.callWaiters == nil {
		g.callWaiters = make(map[string]*callWatch)
	}
	watch := g.callWaiters[dispatchID]
	if watch == nil {
		watch = &callWatch{done: make(chan struct{})}
		g.callWaiters[dispatchID] = watch
	}
	return watch
}

func (g *Gateway) watchCallLocked(dispatchID string, original bool) *callWatch {
	watch := g.callWatchLocked(dispatchID)
	watch.waiters++
	if original {
		watch.original = true
	}
	if g.callWatched != nil {
		g.callWatched <- dispatchID
	}
	return watch
}

func (g *Gateway) deliverCallLocked(msg proto.WSMessage) {
	if watch := g.callWaiters[msg.DispatchID]; watch != nil && watch.waiters > 0 && g.beforeResultSend != nil {
		g.beforeResultSend()
	}
	g.completeCallWatchLocked(msg.DispatchID, msg, nil)
}

func (g *Gateway) completeCallWatchLocked(dispatchID string, msg proto.WSMessage, err error) {
	watch := g.callWaiters[dispatchID]
	if watch == nil {
		return
	}
	if watch.original && msg.Status == proto.PARTIAL {
		watch.result = msg
	}
	watch.err = err
	if watch.timer != nil {
		watch.timer.Stop()
	}
	delete(g.callWaiters, dispatchID)
	close(watch.done)
}

func (g *Gateway) observeCall(ctx context.Context, row *callRow, wait time.Duration) (*callResponse, error) {
	if wait <= 0 || row.Status != proto.CallRunning {
		return g.projectCallResponse(row, nil)
	}
	// The second read and registration share the result writer's lock.
	g.mu.Lock()
	current, err := g.getCall(row.TokenID, row.CallID)
	if err != nil || current == nil || current.Status != proto.CallRunning {
		g.mu.Unlock()
		return g.projectCallResponse(current, err)
	}
	watch := g.watchCallLocked(current.DispatchID, false)
	g.mu.Unlock()
	return g.waitCall(ctx, current, watch, wait, false)
}

func (g *Gateway) waitCall(ctx context.Context, row *callRow, watch *callWatch, wait time.Duration, original bool) (*callResponse, error) {
	if wait > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, wait)
		defer cancel()
	}
	select {
	case <-watch.done:
	case <-ctx.Done():
	}
	return g.abandonCall(row.DispatchID, row.TokenID, row.CallID, watch, original)
}

// Departure does not change the row. If delivery won the lock, preserve its
// original frame even when the HTTP context became done at the same time.
func (g *Gateway) abandonCall(dispatchID, tokenID, callID string, watch *callWatch, original bool) (*callResponse, error) {
	var result proto.WSMessage
	var err error
	g.mu.Lock()
	select {
	case <-watch.done:
		err = watch.err
		if original {
			result = watch.result
			watch.result = proto.WSMessage{}
		}
	default:
		watch.waiters--
		if original {
			watch.original = false
		}
		if watch.waiters == 0 && watch.timer == nil {
			delete(g.callWaiters, dispatchID)
		}
	}
	g.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return g.finishCall(tokenID, callID, result)
}

func (g *Gateway) markCallUnknown(tokenID, callID string) (*callResponse, error) {
	g.mu.Lock()
	err := g.markCallUnknownLocked(tokenID, callID)
	g.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return g.projectCallResponse(g.getCall(tokenID, callID))
}

func (g *Gateway) markCallUnknownLocked(tokenID, callID string) error {
	ids, err := transitionCalls(g.db, proto.CallUnknown, "", proto.CallUnknown, []string{proto.CallRunning},
		`token_id = ? AND call_id = ?`, tokenID, callID)
	if err != nil {
		return err
	}
	for _, dispatchID := range ids {
		g.deliverCallLocked(proto.WSMessage{DispatchID: dispatchID, Status: proto.CallUnknown})
	}
	return nil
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
