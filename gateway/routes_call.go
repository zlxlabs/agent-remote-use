package gateway

import (
	"encoding/json"
	"errors"
	"net/http"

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
// RUNNING → 标 FAILED(CANCELED) 并推送 call_cancel 给节点终止进程树；
// 其他状态幂等返回现状。客户端取消不影响租约；节点断连时进程照跑，
// 上报的真实结果不会覆盖已定的 FAILED（updateCallByDispatch 只更新
// RESULT_UNKNOWN）。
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
	if row.Status == proto.CallRunning {
		// 条件更新：只有仍在 RUNNING 时才取消，结果已到（终态落库）后
		// cancel 不覆盖真实结果。
		hit, err := g.cancelRunningCall(row.TokenID, row.CallID)
		if err != nil {
			writeErr(w, err)
			return
		}
		if hit {
			g.mu.Lock()
			sess := g.conns[row.Device]
			g.mu.Unlock()
			if sess != nil {
				// 先唤醒等待方（伪造终态消息，与已落库的 FAILED 一致），再
				// 通知节点终止进程树：节点回的结果若先到，等待方会拿到真实
				// 结果并试图覆盖 FAILED(CANCELED)（cancel 竞态，P1）。
				sess.deliver(proto.WSMessage{
					DispatchID: row.DispatchID,
					Status:     proto.CallFailed,
					Error:      "CANCELED",
				})
				cancelMsg := proto.WSMessage{
					Type:       proto.WSCallCancel,
					DispatchID: row.DispatchID,
					CallID:     row.CallID,
					LeaseID:    row.LeaseID,
					Device:     row.Device,
				}
				if err := sess.write(cancelMsg); err != nil {
					proto.Log(row.CallID, row.LeaseID, row.Device, "call_cancel write: "+err.Error())
				}
			}
			writeJSON(w, http.StatusOK, &callResponse{CallID: row.CallID, Status: proto.CallFailed, Error: "CANCELED"})
			return
		}
	}
	resp, err := g.projectCallResponse(row, nil)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleCallResult 返回调用状态（RUNNING/SUCCEEDED/FAILED/RESULT_UNKNOWN/LOST）。
// 校验 User 一致与令牌对调用所在资源的白名单权限，管理员除外。
func handleCallResult(g *Gateway, id *identity, w http.ResponseWriter, r *http.Request) {
	callID := r.PathValue("id")
	if callID == "" {
		writeErr(w, proto.NewError(proto.BAD_REQUEST, "call id required"))
		return
	}
	row, err := g.findCallForIdentity(callID, id)
	if err != nil {
		writeErr(w, callLookupErr(callID, err))
		return
	}
	resp, err := g.projectCallResponse(row, nil)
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
		// Wait=false 时下发后立即返回 RUNNING（MCP device_exec 长调用），
		// Agent 用 call result 轮询；默认 true 阻塞等结果。
		Wait *bool `json:"wait"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if req.CallID == "" || req.LeaseID == "" || req.Resource == "" || req.Tool == "" {
		writeErr(w, proto.NewError(proto.BAD_REQUEST, "call_id, lease_id, resource, tool required"))
		return
	}
	resp, err := g.dispatchCall(r.Context(), id, req.Wait == nil || *req.Wait, req.CallID, req.LeaseID, req.Resource, req.Tool, req.Params)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}
