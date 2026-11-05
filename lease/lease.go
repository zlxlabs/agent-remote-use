package lease

import (
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

const DefaultTTL = 15 * time.Minute

type Lease struct {
	ID            string
	Device        string
	Resource      string
	HolderTokenID string
	TTL           time.Duration
	CreatedAt     time.Time
	ExpiresAt     time.Time
	ReleasedAt    *time.Time
}

func occupied(active []*Lease, device, resource string) bool {
	for _, l := range active {
		if l != nil && l.ReleasedAt == nil && l.Device == device && l.Resource == resource {
			return true
		}
	}
	return false
}

func Acquire(now time.Time, id string, active []*Lease, device, resource, holder string, ttl time.Duration) (*Lease, error) {
	if device == "" || resource == "" {
		return nil, proto.NewError(proto.BAD_REQUEST, "device and resource required")
	}
	if occupied(active, device, resource) {
		return nil, proto.NewError(proto.BUSY, "resource occupied")
	}
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	return &Lease{
		ID:            id,
		Device:        device,
		Resource:      resource,
		HolderTokenID: holder,
		TTL:           ttl,
		CreatedAt:     now,
		ExpiresAt:     now.Add(ttl),
	}, nil
}

func Release(now time.Time, l *Lease) (*Lease, error) {
	if l == nil {
		return nil, proto.NewError(proto.NOT_FOUND, "lease not found")
	}
	out := *l
	if out.ReleasedAt == nil {
		t := now
		out.ReleasedAt = &t
	}
	return &out, nil
}
