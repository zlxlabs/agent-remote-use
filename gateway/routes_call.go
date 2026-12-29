package gateway

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func init() { registerRoutes(callRoutes()...) }

// callLookupErr 保持鉴权行为不变，错误信息补上 call_id：同一批请求里
// 无法从「无白名单/查无此调用」区分是哪次调用被拒。
func callLookupErr(callID string, err error) error {
	var pe *proto.Error
	if errors.As(err, &pe) {
		return proto.NewError(pe.Code, pe.Message+" (call_id "+callID+")")
	}
	return err
}

func callRoutes() []route {
	return []route{
		{method: "POST", path: "/v1/calls", kinds: agentOnly, fn: handleCall},
		{method: "GET", path: "/v1/calls/{id}", kinds: agentOrAdmin, fn: handleCallResult},
		{method: "POST", path: "/v1/calls/{id}/cancel", kinds: agentOrAdmin, fn: handleCallCancel},
	}
}

// handleCallCancel 终止一个在途调用（aru call cancel / MCP call_cancel）。
// RUNNING 迁移为 FAILED(CANCELED)；RESULT_UNKNOWN 保持原状态并请求节点取消。
// 未知调用取消后继续查询原编号，以节点真实结果定局。
func handleCallCancel(g *Gateway, id *identity, w http.ResponseWriter, r *http.Request) {
	callID := r.PathValue("id")
	if callID == "" {
		writeErr(w, proto.NewError(proto.BAD_REQUEST, "call id required"))
		return
	}
	var req struct {
		Lease string `json:"lease"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	row, err := g.findCallForIdentity(callID, id)
	if err != nil {
		writeErr(w, callLookupErr(callID, err))
		return
	}
	// agent 取消在途调用必须出示调用所属租约的句柄（#215）；管理员豁免。
	if id.kind != proto.KindAdmin {
		l, err := g.holderLease(req.Lease, id)
		if err != nil {
			writeErr(w, err)
			return
		}
		if l.ID != row.LeaseID {
			writeErr(w, proto.NewError(proto.UNAUTHORIZED, errLeaseHandleMsg))
			return
		}
	}
	var response *callResponse
	if row.Status == proto.CallRunning {
		hit, err := g.cancelRunningCall(row.TokenID, row.CallID)
		if err != nil {
			writeErr(w, err)
			return
		}
		if hit {
			response = &callResponse{CallID: row.CallID, Status: proto.CallFailed, Error: "CANCELED"}
		}
	}
	g.mu.Lock()
	current, err := g.getCall(row.TokenID, row.CallID)
	if err != nil {
		g.mu.Unlock()
		writeErr(w, err)
		return
	}
	if response == nil && current != nil && current.Status == proto.CallUnknown {
		response = &callResponse{CallID: current.CallID, Status: proto.CallUnknown}
	}
	sess := g.conns[row.Device]
	g.mu.Unlock()
	if response != nil {
		sent := false
		if sess != nil {
			msg := proto.WSMessage{Type: proto.WSCallCancel, DispatchID: row.DispatchID, CallID: row.CallID, LeaseID: row.LeaseID, Device: row.Device}
			if err := sess.write(msg); err != nil {
				proto.Log(row.CallID, row.LeaseID, row.Device, "call_cancel write: "+err.Error())
			} else {
				sent = true
			}
		}
		response.CancelSent = &sent
		writeJSON(w, http.StatusOK, response)
		return
	}
	resp, err := g.projectCallResponse(current, nil)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// parseCallWait distinguishes an omitted wait_ms (endpoint default) from zero.
func parseCallWait(r *http.Request, defaultWait time.Duration) (time.Duration, error) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return 0, proto.NewError(proto.BAD_REQUEST, "invalid call query")
	}
	values, ok := query["wait_ms"]
	if !ok {
		return defaultWait, nil
	}
	if len(values) == 1 {
		ms, err := strconv.ParseInt(values[0], 10, 64)
		if err == nil && ms >= 0 {
			return time.Duration(min(ms, proto.MaxCallWait.Milliseconds())) * time.Millisecond, nil
		}
	}
	return 0, proto.NewError(proto.BAD_REQUEST, "wait_ms must be one non-negative integer")
}

// handleCallResult 返回调用状态（RUNNING/SUCCEEDED/FAILED/RESULT_UNKNOWN/LOST）。
// 校验 User 一致与令牌对调用所在资源的白名单权限，管理员除外。
func handleCallResult(g *Gateway, id *identity, w http.ResponseWriter, r *http.Request) {
	callID := r.PathValue("id")
	if callID == "" {
		writeErr(w, proto.NewError(proto.BAD_REQUEST, "call id required"))
		return
	}
	wait, err := parseCallWait(r, 0)
	if err != nil {
		writeErr(w, err)
		return
	}
	row, err := g.findCallForIdentity(callID, id)
	if err != nil {
		writeErr(w, callLookupErr(callID, err))
		return
	}
	resp, err := g.observeCall(r.Context(), row, wait)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func handleCall(g *Gateway, id *identity, w http.ResponseWriter, r *http.Request) {
	var req struct {
		CallID   string          `json:"call_id"`
		LeaseID  string          `json:"lease_id"`
		Resource string          `json:"resource"`
		Tool     string          `json:"tool"`
		Params   json.RawMessage `json:"params"`
		Wait     *bool           `json:"wait"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if req.CallID == "" || req.LeaseID == "" || req.Resource == "" || req.Tool == "" {
		writeErr(w, proto.NewError(proto.BAD_REQUEST, "call_id, lease_id, resource, tool required"))
		return
	}
	wait, err := parseCallWait(r, waitForExecution)
	if err != nil {
		writeErr(w, err)
		return
	}
	if (req.Wait != nil && !*req.Wait) || r.URL.Query().Get("wait") == "false" {
		wait = 0
	}
	resp, err := g.dispatchCall(r.Context(), id, wait, req.CallID, req.LeaseID, req.Resource, req.Tool, req.Params)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}
