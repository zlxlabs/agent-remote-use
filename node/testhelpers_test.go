package node

import (
	"context"
	"time"
)

// cleanupResource 跑适配器清理；免清理适配器必须显式声明非空理由。
func (n *Node) cleanupResource(leaseID, resource string) error {
	ctx, cancel := n.reclaimDeadline(time.Now())
	defer cancel()
	return n.cleanupResourceUntil(ctx, leaseID, resource)
}

// drainInflight shares one timeout across the entire call set.
func drainInflight(pending []*inflightCall, timeout time.Duration) bool {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return drainInflightUntil(ctx, pending)
}
