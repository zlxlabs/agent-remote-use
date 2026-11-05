package gateway

import (
	"database/sql"
	"time"

	"github.com/zlxlabs/agent-remote-use/lease"
	"github.com/zlxlabs/agent-remote-use/proto"
)

type deviceRow struct {
	Name            string
	NodeTokenID     string
	ProtocolVersion string
	BootID          string
	Status          string
	LastSeen        sql.NullInt64
	CreatedAt       int64
}

func (g *Gateway) insertDevice(name, tokenID string) error {
	_, err := g.db.Exec(
		`INSERT INTO devices(name, node_token_id, status, created_at) VALUES (?, ?, ?, ?)`,
		name, tokenID, proto.DeviceOffline, g.clock.Now().Unix(),
	)
	return err
}

func (g *Gateway) getDevice(name string) (*deviceRow, error) {
	row := g.db.QueryRow(`SELECT name, node_token_id, protocol_version, boot_id, status, last_seen, created_at FROM devices WHERE name = ?`, name)
	var d deviceRow
	if err := row.Scan(&d.Name, &d.NodeTokenID, &d.ProtocolVersion, &d.BootID, &d.Status, &d.LastSeen, &d.CreatedAt); err != nil {
		if err == sql.ErrNoRows {
			return nil, proto.NewError(proto.NO_MATCH, "device not found")
		}
		return nil, err
	}
	return &d, nil
}

func (g *Gateway) setDeviceStatus(name, status, version, bootID string) error {
	_, err := g.db.Exec(
		`UPDATE devices SET status = ?, protocol_version = ?, boot_id = ?, last_seen = ? WHERE name = ?`,
		status, version, bootID, g.clock.Now().Unix(), name,
	)
	return err
}

func (g *Gateway) markOffline(name string) error {
	_, err := g.db.Exec(`UPDATE devices SET status = ?, last_seen = ? WHERE name = ?`, proto.DeviceOffline, g.clock.Now().Unix(), name)
	return err
}

func (g *Gateway) listDevices() ([]deviceRow, error) {
	rows, err := g.db.Query(`SELECT name, node_token_id, protocol_version, boot_id, status, last_seen, created_at FROM devices ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []deviceRow
	for rows.Next() {
		var d deviceRow
		if err := rows.Scan(&d.Name, &d.NodeTokenID, &d.ProtocolVersion, &d.BootID, &d.Status, &d.LastSeen, &d.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (g *Gateway) loadActiveLeases() ([]*lease.Lease, error) {
	rows, err := g.db.Query(`SELECT id, device, resource, holder_token_id, ttl_seconds, created_at, expires_at, released_at FROM leases WHERE released_at IS NULL`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*lease.Lease
	for rows.Next() {
		l, err := scanLease(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanLease(s rowScanner) (*lease.Lease, error) {
	var (
		id, device, resource, holder string
		ttl, created, expires        int64
		released                     sql.NullInt64
	)
	if err := s.Scan(&id, &device, &resource, &holder, &ttl, &created, &expires, &released); err != nil {
		return nil, err
	}
	l := &lease.Lease{
		ID:            id,
		Device:        device,
		Resource:      resource,
		HolderTokenID: holder,
		TTL:           time.Duration(ttl) * time.Second,
		CreatedAt:     time.Unix(created, 0).UTC(),
		ExpiresAt:     time.Unix(expires, 0).UTC(),
	}
	if released.Valid {
		t := time.Unix(released.Int64, 0).UTC()
		l.ReleasedAt = &t
	}
	return l, nil
}

func (g *Gateway) getLease(id string) (*lease.Lease, error) {
	row := g.db.QueryRow(`SELECT id, device, resource, holder_token_id, ttl_seconds, created_at, expires_at, released_at FROM leases WHERE id = ?`, id)
	l, err := scanLease(row)
	if err == sql.ErrNoRows {
		return nil, proto.NewError(proto.NOT_FOUND, "lease not found")
	}
	return l, err
}

func (g *Gateway) insertLease(l *lease.Lease) error {
	_, err := g.db.Exec(
		`INSERT INTO leases(id, device, resource, holder_token_id, ttl_seconds, created_at, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		l.ID, l.Device, l.Resource, l.HolderTokenID, int64(l.TTL/time.Second), l.CreatedAt.Unix(), l.ExpiresAt.Unix(),
	)
	return err
}

func (g *Gateway) saveReleased(l *lease.Lease) error {
	if l.ReleasedAt == nil {
		return proto.NewError(proto.INTERNAL, "released_at missing")
	}
	_, err := g.db.Exec(`UPDATE leases SET released_at = ? WHERE id = ?`, l.ReleasedAt.Unix(), l.ID)
	return err
}

type callRow struct {
	TokenID    string
	CallID     string
	ParamsHash string
	LeaseID    string
	Device     string
	Resource   string
	Tool       string
	Params     string
	Status     string
	Result     sql.NullString
	Err        sql.NullString
}

func (g *Gateway) insertCall(c callRow) error {
	_, err := g.db.Exec(
		`INSERT INTO calls(token_id, call_id, params_hash, lease_id, device, resource, tool, params, status, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.TokenID, c.CallID, c.ParamsHash, c.LeaseID, c.Device, c.Resource, c.Tool, c.Params, c.Status, g.clock.Now().Unix(),
	)
	return err
}

func (g *Gateway) getCall(tokenID, callID string) (*callRow, error) {
	row := g.db.QueryRow(
		`SELECT token_id, call_id, params_hash, lease_id, device, resource, tool, params, status, result, error FROM calls WHERE token_id = ? AND call_id = ?`,
		tokenID, callID,
	)
	var c callRow
	if err := row.Scan(&c.TokenID, &c.CallID, &c.ParamsHash, &c.LeaseID, &c.Device, &c.Resource, &c.Tool, &c.Params, &c.Status, &c.Result, &c.Err); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return &c, nil
}

func (g *Gateway) updateCall(tokenID, callID, status, result, errText string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, err := g.db.Exec(
		`UPDATE calls SET status = ?, result = ?, error = ? WHERE token_id = ? AND call_id = ?`,
		status, nullIfEmpty(result), nullIfEmpty(errText), tokenID, callID,
	)
	return err
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}
