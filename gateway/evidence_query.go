package gateway

import "database/sql"

type previousLeaseEvidence struct {
	ID            string `json:"lease_id"`
	EndedNormally bool   `json:"ended_normally"`
}

// 先按设备和资源限定候选，再取最近一条；保留证据既有的 released_at 判断口径。
func (g *Gateway) previousLeaseOfResource(leaseID, device, resource string, createdBefore int64) (*previousLeaseEvidence, error) {
	var previous previousLeaseEvidence
	err := g.db.QueryRow(`SELECT l.id, l.released_at IS NOT NULL
		FROM leases l JOIN lease_resources r ON r.lease_id = l.id
		WHERE l.device = ? AND r.resource = ? AND l.id != ? AND l.created_at <= ?
		ORDER BY l.created_at DESC, l.id DESC LIMIT 1`,
		device, resource, leaseID, createdBefore,
	).Scan(&previous.ID, &previous.EndedNormally)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &previous, nil
}
