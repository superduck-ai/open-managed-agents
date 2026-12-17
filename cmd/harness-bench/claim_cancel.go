package main

import (
	"context"
	"errors"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func (b *bench) cancelClaim(ctx context.Context, t *trial, s db.Session, id string) (time.Time, error) {
	var zero time.Time
	pending, err := t.wait(ctx, "claim-pending", 15*time.Second)
	if err != nil {
		return zero, err
	}
	p := b.children[pending.PID]
	if p == nil {
		return zero, errors.New("missing claim owner")
	}
	at := time.Now()
	if err = b.retire(ctx, t, pending.PID); err != nil {
		return zero, err
	}
	failed, err := t.wait(ctx, "claim_error", 5*time.Second)
	if err != nil {
		return zero, err
	}
	if t.sentImmediate(pending) != (b.strategy != "fixed") {
		return zero, errors.New("unexpected canceled claim NAK")
	}
	next, err := t.wait(ctx, "claim", 15*time.Second)
	if err != nil {
		return zero, err
	}
	if !canceledClaimRecovered(t.Fault, pending, failed, next) {
		return zero, errors.New("missing claim transaction or redelivery evidence")
	}
	t.takeover = next.At
	t.release()
	if err = b.start(ctx, p.name); err != nil {
		return at, err
	}
	if err = b.membership(ctx, 3); err != nil {
		return at, err
	}
	return at, b.verify(ctx, t, s, []string{id})
}

func claimWindowCase(name string) bool { return name == "claim-cancel" || name == "claim-committed" }

func canceledClaimRecovered(fault string, pending, failed, next probe.Event) bool {
	if failed.PID != pending.PID || failed.Lease.Ref != pending.Lease.Ref || failed.Delivery != 1 || failed.Failure != "canceled" || next.Lease.Ref != pending.Lease.Ref || next.PID == pending.PID || next.Route != "global" {
		return false
	}
	if fault == "claim-committed" {
		return next.ResumeKind == db.HarnessTurnRecovery && next.Delivery == 1 && failed.ClaimPhase == "commit" && failed.Lease.Epoch == 1 && next.Lease.Epoch == 2
	}
	return fault == "claim-cancel" && next.ResumeKind == "" && next.Delivery == 2 && failed.ClaimPhase == "transaction" && failed.Lease.Epoch == 0 && next.Lease.Epoch == 1
}
