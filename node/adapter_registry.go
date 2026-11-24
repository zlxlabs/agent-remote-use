package node

import (
	"errors"
	"sort"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

type adapterAttacher func(*Node) error

type adapterLifecycle interface {
	Start() error
	Close() error
}

type leaseObserver interface {
	LeaseGranted(leaseID string)
	LeaseReleased(leaseID string)
}

var adapterAttachers = make(map[string]adapterAttacher)

func registerAdapterAttacher(name string, attach adapterAttacher) {
	adapterAttachers[name] = attach
}

func attachRegisteredAdapters(n *Node) error {
	before := make(map[string]struct{}, len(n.inv))
	for resource := range n.inv {
		before[resource] = struct{}{}
	}
	names := make([]string, 0, len(adapterAttachers))
	for name := range adapterAttachers {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := adapterAttachers[name](n); err != nil {
			return err
		}
	}
	if n.cfg.EnableEcho {
		if err := validateCleanupContract("echo", n.inv["echo"]); err != nil {
			return err
		}
	}
	for _, resource := range n.invokerNames() {
		if _, existed := before[resource]; existed {
			continue
		}
		if err := validateCleanupContract(resource, n.inv[resource]); err != nil {
			return err
		}
	}
	return nil
}

func (n *Node) startAdapters() error {
	for _, resource := range n.invokerNames() {
		lifecycle, ok := n.inv[resource].(adapterLifecycle)
		if !ok {
			continue
		}
		if err := lifecycle.Start(); err != nil {
			reason := err.Error()
			var pe *proto.Error
			if errors.As(err, &pe) && pe.Message != "" {
				reason = pe.Message
			}
			n.markAdapterStartFailure(resource, reason)
			proto.Log("-", "-", n.cfg.Device, "adapter-start-failed resource="+resource+" "+reason)
		}
	}
	return nil
}

func (n *Node) markAdapterStartFailure(resource, reason string) {
	n.adapterFailuresMu.Lock()
	if n.adapterFailures == nil {
		n.adapterFailures = make(map[string]string)
	}
	n.adapterFailures[resource] = reason
	n.adapterFailuresMu.Unlock()
}

func (n *Node) adapterStartFailure(resource string) (string, bool) {
	n.adapterFailuresMu.RLock()
	reason, failed := n.adapterFailures[resource]
	n.adapterFailuresMu.RUnlock()
	return reason, failed
}

func (n *Node) adapterStartReadiness() []proto.ResourceReadiness {
	n.adapterFailuresMu.RLock()
	resources := make([]string, 0, len(n.adapterFailures))
	for resource := range n.adapterFailures {
		resources = append(resources, resource)
	}
	sort.Strings(resources)
	items := make([]proto.ResourceReadiness, 0, len(resources))
	if len(resources) > 0 {
		seq := n.nextReadinessSeq()
		for _, resource := range resources {
			items = append(items, proto.ResourceReadiness{
				Resource: resource, Ready: false, Reason: n.adapterFailures[resource], Seq: seq,
			})
		}
	}
	n.adapterFailuresMu.RUnlock()
	return items
}

func (n *Node) enforceAdapterStartFailures(acc *verdictAcc) {
	for _, resource := range acc.order {
		reason, failed := n.adapterStartFailure(resource)
		if !failed {
			continue
		}
		v := acc.by[resource]
		v.Ready = false
		v.Reason = reason
		if v.Clean == proto.CleanProven {
			v.FailedStep = proto.ReclaimStepHealth
		}
		acc.by[resource] = v
	}
}

func (n *Node) closeAdapters() error {
	var errs []error
	for _, name := range n.invokerNames() {
		if lifecycle, ok := n.inv[name].(adapterLifecycle); ok {
			if err := lifecycle.Close(); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

func (n *Node) invokerNames() []string {
	names := make([]string, 0, len(n.inv))
	for name := range n.inv {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (n *Node) observeLease(leaseID string, resources []string) {
	held := make(map[string]bool, len(resources))
	for _, resource := range resources {
		held[resource] = true
	}
	for resource, inv := range n.inv {
		if observer, ok := inv.(leaseObserver); ok && held[resource] {
			observer.LeaseGranted(leaseID)
		}
	}
}

func (n *Node) releaseLeaseObservers(leaseID string, resources []string) {
	all := len(resources) == 0
	held := make(map[string]bool, len(resources))
	for _, resource := range resources {
		held[resource] = true
	}
	for resource, inv := range n.inv {
		if observer, ok := inv.(leaseObserver); ok && (all || held[resource]) {
			observer.LeaseReleased(leaseID)
		}
	}
}

func wireResources(l *proto.LeaseWire) []string {
	if len(l.Resources) > 0 {
		return l.Resources
	}
	if l.Resource != "" {
		return []string{l.Resource}
	}
	return nil
}

func declarationsOf(inv map[string]Invoker) []proto.AdapterDecl {
	out := make([]proto.AdapterDecl, 0, len(inv))
	seen := make(map[string]bool, len(inv))
	for _, name := range sortedInvokerNames(inv) {
		declarer, ok := inv[name].(declSource)
		if !ok {
			continue
		}
		decl := declarer.Decl()
		if seen[decl.Resource] {
			continue
		}
		seen[decl.Resource] = true
		out = append(out, decl)
	}
	return out
}

func resourceAdaptersOf(inv map[string]Invoker) map[string]string {
	adapters := make(map[string]string, len(inv))
	for _, resource := range sortedInvokerNames(inv) {
		declarer, ok := inv[resource].(declSource)
		if !ok {
			continue
		}
		decl := declarer.Decl()
		if declarationMatchesResource(decl.Resource, resource) {
			adapters[resource] = decl.Name
		}
	}
	return adapters
}

// resourceDigestsOf 按资源返回对应本地声明的 DeclDigest 摘要，键空间与
// resourceAdaptersOf 一致（声明资源模式与实际资源匹配的才计入），随 hello
// 上报供网关与编译期内置声明比对。摘要前把 Resource 实例化为实际资源名，
// 与网关侧约定一致：profile 化适配器 Decl() 上报的资源名形状（实例名或
// 模式形）不再影响比对，摘要核对的是动作/能力/文件/审计白名单字段。
func resourceDigestsOf(inv map[string]Invoker) map[string]string {
	digests := make(map[string]string, len(inv))
	for _, resource := range sortedInvokerNames(inv) {
		declarer, ok := inv[resource].(declSource)
		if !ok {
			continue
		}
		decl := declarer.Decl()
		if declarationMatchesResource(decl.Resource, resource) {
			decl.Resource = resource
			digests[resource] = proto.DeclDigest(decl)
		}
	}
	return digests
}

func declarationMatchesResource(declared, resource string) bool {
	return lease.DeclarationMatches(declared, resource)
}

func sortedInvokerNames(inv map[string]Invoker) []string {
	names := make([]string, 0, len(inv))
	for name := range inv {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
