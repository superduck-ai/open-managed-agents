package harnesslease

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestLeaderElectorAcquireRenewReleaseAndExpiry(t *testing.T) {
	mr, client := newTestRedis(t)
	ctx := context.Background()

	ownerA := NewLeaderElector(client, LeaderOptions{
		KeyPrefix: "test:leader:",
		OwnerID:   "owner-a",
		TTL:       3 * time.Second,
	})
	ownerB := NewLeaderElector(client, LeaderOptions{
		KeyPrefix: "test:leader:",
		OwnerID:   "owner-b",
		TTL:       3 * time.Second,
	})

	ok, err := ownerA.TryLead(ctx, RoleTurnOutbox)
	if err != nil || !ok {
		t.Fatalf("ownerA acquire = (%v, %v), want (true, nil)", ok, err)
	}

	ok, err = ownerB.TryLead(ctx, RoleTurnOutbox)
	if err != nil || ok {
		t.Fatalf("ownerB acquire while held = (%v, %v), want (false, nil)", ok, err)
	}

	ok, err = ownerA.TryLead(ctx, RoleTurnOutbox)
	if err != nil || !ok {
		t.Fatalf("ownerA renew = (%v, %v), want (true, nil)", ok, err)
	}

	ownerB.Release(ctx, RoleTurnOutbox)
	ok, err = ownerB.TryLead(ctx, RoleTurnOutbox)
	if err != nil || ok {
		t.Fatalf("ownerB release should not evict ownerA: (%v, %v)", ok, err)
	}

	ownerA.Release(ctx, RoleTurnOutbox)
	ok, err = ownerB.TryLead(ctx, RoleTurnOutbox)
	if err != nil || !ok {
		t.Fatalf("ownerB acquire after release = (%v, %v), want (true, nil)", ok, err)
	}

	mr.FastForward(4 * time.Second)
	ok, err = ownerA.TryLead(ctx, RoleTurnOutbox)
	if err != nil || !ok {
		t.Fatalf("ownerA acquire after ttl expiry = (%v, %v), want (true, nil)", ok, err)
	}
}

func TestLeaderElectorIndependentRolesAndValidation(t *testing.T) {
	mr, client := newTestRedis(t)
	ctx := context.Background()

	ownerA := NewLeaderElector(client, LeaderOptions{OwnerID: "a", TTL: 3 * time.Second})
	ownerB := NewLeaderElector(client, LeaderOptions{OwnerID: "b", TTL: 3 * time.Second})

	ok, err := ownerA.TryLead(ctx, RoleTurnOutbox)
	if err != nil || !ok {
		t.Fatalf("ownerA turn_outbox = (%v, %v)", ok, err)
	}
	ok, err = ownerB.TryLead(ctx, RoleToolExecuteOutbox)
	if err != nil || !ok {
		t.Fatalf("ownerB tool_execute_outbox = (%v, %v)", ok, err)
	}

	var nilElector *LeaderElector
	if ok, err := nilElector.TryLead(ctx, RoleTurnOutbox); err != nil || !ok {
		t.Fatalf("nil elector = (%v, %v), want (true, nil)", ok, err)
	}
	nilElector.Release(ctx, RoleTurnOutbox)

	noClient := NewLeaderElector(nil, LeaderOptions{OwnerID: "c"})
	if ok, err := noClient.TryLead(ctx, RoleTurnOutbox); err != nil || !ok {
		t.Fatalf("nil client elector = (%v, %v), want (true, nil)", ok, err)
	}
	noClient.Release(ctx, RoleTurnOutbox)

	if ok, err := ownerA.TryLead(ctx, ""); !errors.Is(err, ErrInvalidLeaderRole) || ok {
		t.Fatalf("empty role = (%v, %v), want (false, ErrInvalidLeaderRole)", ok, err)
	}

	mr.Close()
	if ok, err := ownerA.TryLead(ctx, RoleTurnOutbox); err == nil || ok {
		t.Fatalf("closed redis = (%v, %v), want (false, err)", ok, err)
	}
}
