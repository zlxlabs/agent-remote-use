package node

import (
	"sync"
	"sync/atomic"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

var nodeReadinessSeq sync.Map // *Node -> *int64

func (n *Node) nextReadinessSeq() int64 {
	v, _ := nodeReadinessSeq.LoadOrStore(n, new(int64))
	return atomic.AddInt64(v.(*int64), 1)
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

// inspectHealth 把设备探活与逐资源 Health 分成两层：设备级原因（锁屏、
// 权限缺失、禁用）停在 draining；资源级 Health 失败只让该资源未就绪。
func (n *Node) inspectHealth(resources []string) (status, reason string, unready []string) {
	r := n.evaluate()
	if r.DesktopOnly {
		var failed []string
		for _, resource := range resources {
			if lease.IsBrowser(resource) {
				continue
			}
			if resource == lease.ResourceDesktop {
				failed = append(failed, resource)
				continue
			}
			if err := n.resourceHealth(resource); err != nil {
				failed = append(failed, resource)
			}
		}
		if len(failed) > 0 {
			if r.Status == proto.DevicePermissionMissing {
				return proto.ReclaimDraining, "health check: " + r.Reason, nil
			}
			return proto.ReclaimOK, "health check: " + r.Reason, failed
		}
		return proto.ReclaimOK, "", nil
	}
	switch r.Status {
	case proto.DeviceOnline, "":
		var failed []string
		errMsg := ""
		for _, resource := range resources {
			if resource == lease.ResourceDesktop {
				continue
			}
			if err := n.resourceHealth(resource); err != nil {
				failed = append(failed, resource)
				if pe, ok := err.(*proto.Error); ok && pe.Message != "" {
					errMsg = pe.Message
				} else {
					errMsg = err.Error()
				}
			}
		}
		if len(failed) > 0 {
			return proto.ReclaimOK, "health check: " + errMsg, failed
		}
		return proto.ReclaimOK, "", nil
	case proto.DeviceToolUnavailable:
		return proto.ReclaimOK, "health check: " + r.Reason, append([]string{}, resources...)
	default:
		return proto.ReclaimDraining, "health check: " + r.Reason, nil
	}
}

func (n *Node) healthCheck(resources []string) (string, string, []string) {
	return n.inspectHealth(resources)
}
