package node

import (
	"sync/atomic"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

func (n *Node) nextReadinessSeq() int64 {
	return atomic.AddInt64(&n.readinessSeq, 1)
}

type verdictAcc struct {
	order []string
	by    map[string]proto.ResourceVerdict
}

func newVerdictAcc(resources []string) *verdictAcc {
	a := &verdictAcc{
		order: append([]string{}, resources...),
		by:    make(map[string]proto.ResourceVerdict, len(resources)),
	}
	for _, r := range resources {
		a.by[r] = proto.ResourceVerdict{Resource: r, Clean: proto.CleanProven, Ready: true}
	}
	return a
}

func (a *verdictAcc) failAll(step, reason string) {
	for _, r := range a.order {
		a.failOne(r, step, reason)
	}
}

func (a *verdictAcc) failOne(resource, step, reason string) {
	a.by[resource] = proto.ResourceVerdict{
		Resource:   resource,
		Clean:      proto.CleanUnknown,
		FailedStep: step,
		Ready:      false,
		Reason:     reason,
	}
}

func (a *verdictAcc) setActorPossible(resource string, possible bool) {
	if v, ok := a.by[resource]; ok {
		v.ActorPossible = &possible
		a.by[resource] = v
	}
}

func (a *verdictAcc) unready(resource, reason string) {
	v, ok := a.by[resource]
	if !ok || v.Clean != proto.CleanProven {
		return
	}
	v.Ready = false
	v.FailedStep = proto.ReclaimStepHealth
	v.Reason = reason
	a.by[resource] = v
}

func (a *verdictAcc) stamp(seq int64) []proto.ResourceVerdict {
	out := make([]proto.ResourceVerdict, 0, len(a.order))
	for _, r := range a.order {
		v := a.by[r]
		v.Seq = seq
		out = append(out, v)
	}
	return out
}

func failedFromVerdicts(vs []proto.ResourceVerdict) []string {
	var out []string
	for _, v := range vs {
		if v.Clean != proto.CleanProven || !v.Ready {
			out = append(out, v.Resource)
		}
	}
	return out
}

// inspectHealth 只为依赖桌面会话的资源探查设备状态。整批 draining 会阻止
// 网关恢复任何资源；混合批次改用 unready 列出受阻资源，保留健康的无头资源。
func (n *Node) inspectHealth(resources []string) (status, reason string, unready []string) {
	var device StatusSnap
	probed, hasHeadless, draining := false, false, false
	for _, resource := range resources {
		headless := lease.IsHeadlessCapable(resource)
		if headless {
			hasHeadless = true
		} else {
			if !probed {
				device = n.evaluate()
				probed = true
			}
			switch {
			case !device.DesktopOnly && (device.Status == proto.DeviceOnline || device.Status == ""):
				if resource == lease.ResourceDesktop {
					continue // 设备探活已经检查过 agent-desktop。
				}
			case device.DesktopOnly && lease.IsBrowser(resource):
				if !n.shouldCheckResourceHealth(resource, false) {
					continue
				}
			case device.DesktopOnly && resource != lease.ResourceDesktop:
				// 其他资源仍检查各自的 Health。
			default:
				draining = device.Status != proto.DeviceToolUnavailable
				unready = append(unready, resource)
				reason = device.Reason
				continue
			}
		}
		if err := n.resourceHealth(resource); err != nil {
			unready = append(unready, resource)
			if !headless && device.DesktopOnly && !lease.IsBrowser(resource) {
				reason = device.Reason
			} else if pe, ok := err.(*proto.Error); ok && pe.Message != "" {
				reason = pe.Message
			} else {
				reason = err.Error()
			}
		}
	}
	if draining && !hasHeadless {
		return proto.ReclaimDraining, "health check: " + device.Reason, nil
	}
	if len(unready) > 0 {
		return proto.ReclaimOK, "health check: " + reason, unready
	}
	return proto.ReclaimOK, "", nil
}

func (n *Node) healthCheck(resources []string) (string, string, []string) {
	return n.inspectHealth(resources)
}
