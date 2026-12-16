package gateway

import (
	"database/sql"

	"github.com/zlxlabs/agent-remote-use/proto"
)

type previousLeaseEvidence struct {
	ID            string `json:"lease_id"`
	EndedNormally bool   `json:"ended_normally"`
	EndReason     string `json:"end_reason,omitempty"`
}

// 先按设备和资源限定候选，再取最近一条；只由持久化结束原因判断正常结束。
func (g *Gateway) previousLeaseOfResource(leaseID, device, resource string, createdBefore int64) (*previousLeaseEvidence, error) {
	var previous previousLeaseEvidence
	err := g.db.QueryRow(`SELECT l.id, l.end_reason
		FROM leases l JOIN lease_resources r ON r.lease_id = l.id
		WHERE l.device = ? AND r.resource = ? AND l.id != ? AND l.created_at <= ?
		AND l.removed_device_id = (SELECT removed_device_id FROM leases WHERE id = ?)
		ORDER BY l.created_at DESC, l.id DESC LIMIT 1`,
		device, resource, leaseID, createdBefore, leaseID,
	).Scan(&previous.ID, &previous.EndReason)
	if err == sql.ErrNoRows {
		var exists bool
		err = g.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM leases l JOIN lease_resources r ON r.lease_id = l.id
			WHERE l.device = ? AND r.resource = ? AND l.id != ? AND l.created_at <= ? AND l.removed_device_id = 'legacy')`,
			device, resource, leaseID, createdBefore).Scan(&exists)
		if err != nil {
			return nil, err
		}
		if exists {
			return &previousLeaseEvidence{ID: ""}, nil
		}
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	previous.EndedNormally = previous.EndReason == proto.ReclaimRelease
	return &previous, nil
}
