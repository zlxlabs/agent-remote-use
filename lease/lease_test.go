package lease

import (
	"testing"
	"time"

	"github.com/zlxlabs/agent-remote-use/proto"
)

func TestAcquireBusyAndRelease(t *testing.T) {
	now := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
	clock := Frozen{T: now}
	l1, err := Acquire(clock.Now(), "l1", nil, "mac1", "echo", "tok-a", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if l1.ExpiresAt != now.Add(time.Minute) {
		t.Fatalf("ttl not stored: %v", l1.ExpiresAt)
	}
	_, err = Acquire(clock.Now(), "l2", []*Lease{l1}, "mac1", "echo", "tok-b", time.Minute)
	if !proto.Is(err, proto.BUSY) {
		t.Fatalf("want BUSY, got %v", err)
	}
	released, err := Release(clock.Now(), l1)
	if err != nil {
		t.Fatal(err)
	}
	again, err := Acquire(clock.Now(), "l3", []*Lease{released}, "mac1", "echo", "tok-b", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if again.ID != "l3" {
		t.Fatalf("id=%s", again.ID)
	}
	againRelease, err := Release(clock.Now(), released)
	if err != nil {
		t.Fatal(err)
	}
	if againRelease.ReleasedAt == nil {
		t.Fatal("idempotent release lost timestamp")
	}
}

func TestAcquireRejectsEmpty(t *testing.T) {
	_, err := Acquire(time.Time{}, "l1", nil, "", "echo", "t", 0)
	if !proto.Is(err, proto.BAD_REQUEST) {
		t.Fatalf("got %v", err)
	}
}
