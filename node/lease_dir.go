package node

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// The node's exec/files paths require DataDir. Desktop's screenshot producer
// instead uses the system temporary directory when DataDir is not set.
func (n *Node) reclaimLeaseDir(leaseID string) (string, error) {
	if !filepath.IsLocal(leaseID) || leaseID == "." || strings.ContainsAny(leaseID, `/\`) {
		return "", fmt.Errorf("invalid lease ID for reclaim directory")
	}
	if n.cfg.DataDir == "" {
		return filepath.Join(os.TempDir(), "leases", leaseID), nil
	}
	return n.leaseDir(leaseID), nil
}

func (n *Node) removeLeaseDir(leaseID string) error {
	dir, err := n.reclaimLeaseDir(leaseID)
	if err != nil {
		return err
	}
	// The temporary directory can be shared: don't follow a parent symlink
	// outside its root. Remove only the validated lease component.
	if n.cfg.DataDir == "" {
		root, err := os.OpenRoot(filepath.Dir(filepath.Dir(dir)))
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("open temporary lease root: %w", err)
		}
		defer root.Close()
		if err := root.RemoveAll(filepath.Join("leases", leaseID)); err != nil {
			return fmt.Errorf("remove temporary lease dir: %w", err)
		}
		return nil
	}
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("remove lease dir: %w", err)
	}
	return nil
}
