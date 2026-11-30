package node

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Reclaim uses the same directory as call preparation and exec, including the
// relative leases/<id> path when the node was run without a data directory.
func (n *Node) reclaimLeaseDir(leaseID string) (string, error) {
	if !filepath.IsLocal(leaseID) || leaseID == "." || strings.ContainsAny(leaseID, `/\`) {
		return "", fmt.Errorf("invalid lease ID for reclaim directory")
	}
	return n.leaseDir(leaseID), nil
}

func (n *Node) removeLeaseDir(leaseID string) error {
	dir, err := n.reclaimLeaseDir(leaseID)
	if err != nil {
		return err
	}
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("remove lease dir: %w", err)
	}
	return nil
}
