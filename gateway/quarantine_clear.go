package gateway

import (
	"net/http"
	"strings"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

// 持有者自解除隔离（#236）：触发 restart/expired 隔离的租约，原持有者出示
// 自己的租约句柄即可解除这次隔离，不必找管理员——最了解桌面状态的就是
// 原持有者。revoked 是管理员显式回收，不在此列，仍须管理员处理。
// 下发与管理员 clear 走同一条验证路径（clearDeviceResult + dispatchClear），
// 节点重跑清理与健康检查全部通过才放回可用；目标只限本租约触发的隔离资源。

const clearQuarantineConflictMsg = "no quarantine caused by this lease that the holder may clear"

// quarantineClearedByHolder 是失败可见性标记，需可 grep。
const quarantineClearedByHolder = "quarantine cleared by holder"

func init() { registerRoutes(quarantineClearRoutes()...) }

func quarantineClearRoutes() []route {
	return []route{
		{method: "POST", path: "/v1/leases/clear-quarantine", kinds: agentOnly, fn: handleLeaseClearQuarantine},
	}
}

func handleLeaseClearQuarantine(g *Gateway, id *identity, w http.ResponseWriter, r *http.Request) {
	var req struct {
		Lease string `json:"lease"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	// 句柄校验不区分租约是否已释放：哈希仍在库里，触发隔离的租约通常已结束。
	l, err := g.holderLease(req.Lease, id)
	if err != nil {
		writeErr(w, err)
		return
	}
	targets, deferred, inflight, available, err := g.clearTargetsForDeviceFiltered(l.Device, func(s resourceStateRow) bool {
		return s.State == lease.StateQuarantined && s.LeaseID == l.ID &&
			(s.Reason == proto.ReclaimRestart || s.Reason == proto.ReclaimExpired)
	})
	if err != nil {
		writeErr(w, err)
		return
	}
	if len(targets) == 0 && len(inflight) == 0 && len(deferred) == 0 {
		writeErr(w, proto.NewError(proto.CONFLICT, clearQuarantineConflictMsg))
		return
	}
	cleared, pending, skipped, err := g.clearDeviceResult(l.Device, targets, deferred, inflight, available)
	if err != nil {
		writeErr(w, err)
		return
	}
	if len(pending) > 0 {
		res := make([]string, 0, len(targets))
		for _, t := range targets {
			res = append(res, t.resource)
		}
		// 日志只带标签与资源名，不带 secret；句柄 secret 不进日志。
		proto.Log("-", l.ID, l.Device, quarantineClearedByHolder+" holder="+l.HolderLabel+" resources="+strings.Join(res, ","))
	}
	writeJSON(w, http.StatusOK, map[string]any{"cleared": cleared, "pending": pending, "skipped": skipped})
}
