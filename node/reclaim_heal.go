package node

import (
	"slices"
	"strings"

	"github.com/zlxlabs/agent-remote-use/proto"
)

// healInflightReclaim 在本进程的在途调用全部返回后，复用 runClear 的清理结果
// 生成逻辑；清理任一步未证明成功就保持隔离，且不重试。
func (n *Node) healInflightReclaim(leaseID string, pending []*inflightCall, resources []string, leaseEnded bool, originalReason string, reply func(proto.WSMessage) error) {
	result, healed, ok := n.cleanInflightReclaim(leaseID, pending, resources, leaseEnded, originalReason)
	if !ok {
		proto.Log("-", leaseID, n.cfg.Device, "reclaim-self-heal failed status="+result.Status+" "+result.Error)
		for _, verdict := range result.ResourceVerdicts {
			if verdict.Clean != proto.CleanProven || !verdict.Ready {
				proto.Log("-", leaseID, n.cfg.Device, "reclaim-self-heal failed resource="+verdict.Resource+" step="+verdict.FailedStep+" "+verdict.Reason)
			}
		}
		return
	}
	proto.Log("-", leaseID, n.cfg.Device, "reclaim-self-heal cleaned resources="+strings.Join(resources, ","))
	if err := reply(healed); err != nil {
		proto.Log("-", leaseID, n.cfg.Device, "reclaim-self-heal write: "+err.Error())
	}
}

func (n *Node) cleanInflightReclaim(leaseID string, pending []*inflightCall, resources []string, leaseEnded bool, originalReason string) (proto.WSMessage, proto.WSMessage, bool) {
	returned := make([]string, 0, len(pending))
	for _, call := range pending {
		<-call.done
		returned = append(returned, call.dispatchID)
	}
	slices.Sort(returned)
	result := n.clearResult(proto.WSMessage{
		Type: proto.WSReclaimClear, Op: proto.ReclaimSelfHeal,
		LeaseID: leaseID, Device: n.cfg.Device,
		Resources: resources, LeaseEnded: leaseEnded,
	})
	if result.Status != proto.ReclaimOK || len(result.ResourceVerdicts) != len(resources) {
		return result, proto.WSMessage{}, false
	}
	for _, verdict := range result.ResourceVerdicts {
		if verdict.Clean != proto.CleanProven || !verdict.Ready {
			return result, proto.WSMessage{}, false
		}
	}
	healed := proto.WSMessage{
		Type: proto.WSReclaimHealed, LeaseID: leaseID, Device: n.cfg.Device,
		BootID: n.bootID, Resources: resources, OriginalReason: originalReason,
		ReturnedDispatchIDs: &returned,
	}
	return result, healed, true
}
