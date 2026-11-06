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
	return nil
}

func (n *Node) startAdapters() error {
	started := make([]adapterLifecycle, 0, len(n.inv))
	for _, name := range n.invokerNames() {
		lifecycle, ok := n.inv[name].(adapterLifecycle)
		if !ok {
			continue
		}
		if err := lifecycle.Start(); err != nil {
			return errors.Join(err, closeStartedAdapters(started))
		}
		started = append(started, lifecycle)
	}
	return nil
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

func closeStartedAdapters(started []adapterLifecycle) error {
	var errs []error
	for i := len(started) - 1; i >= 0; i-- {
		if err := started[i].Close(); err != nil {
			errs = append(errs, err)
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

func declarationMatchesResource(declared, resource string) bool {
	if declared == resource {
		return true
	}
	return declared == "browser:*" && lease.IsBrowser(resource)
}

func sortedInvokerNames(inv map[string]Invoker) []string {
	names := make([]string, 0, len(inv))
	for name := range inv {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
