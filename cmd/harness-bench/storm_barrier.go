package main

import (
	"context"
	"errors"
	"fmt"
	"time"
)

const (
	snapshotInBarrier = "in_barrier"
	snapshotAfterAck  = "after_fresh_ack"
)

type stormBarrier struct {
	SnapshotPhase string            `json:"snapshot_phase"`
	Start         time.Time         `json:"snapshot_start"`
	End           time.Time         `json:"snapshot_end"`
	SnapshotUS    int64             `json:"snapshot_us"`
	Rows          []stormBarrierRow `json:"rows"`
	ExcludingWait sample            `json:"ack_excluding_wait"`
}

type stormBarrierRow struct {
	ID       string `json:"id"`
	BeforeUS int64  `json:"before_us"`
	WaitUS   int64  `json:"wait_us"`
	AfterUS  int64  `json:"after_us"`
	TotalUS  int64  `json:"total_us"`
}

func (b *bench) sampleStormPG(ctx context.Context, p *stormProof) error {
	p.Barrier.Start = time.Now()
	pg, err := b.pgActivity(ctx)
	p.Barrier.End = time.Now()
	p.PG = pg
	return err
}

func (p *stormBarrier) validSnapshot(r *stormTurn, ack time.Time) bool {
	if p == nil || p.Start.IsZero() || p.End.Before(p.Start) {
		return false
	}
	switch p.SnapshotPhase {
	case snapshotInBarrier:
		return !p.Start.Before(r.partial) && !p.End.After(r.unblocked)
	case snapshotAfterAck:
		return !p.Start.Before(ack)
	default:
		return false
	}
}

func (p *stormBarrier) record(r *stormTurn, ack time.Time) error {
	if r.sent.IsZero() || r.partial.Before(r.sent) || r.unblocked.Before(r.partial) || ack.Before(r.unblocked) || !p.validSnapshot(r, ack) {
		return errors.New("invalid storm barrier timestamps")
	}
	before := r.partial.Sub(r.sent).Microseconds()
	release := r.unblocked.Sub(r.sent).Microseconds()
	total := ack.Sub(r.sent).Microseconds()
	p.Rows = append(p.Rows, stormBarrierRow{ID: r.ID, BeforeUS: before, WaitUS: release - before, AfterUS: total - release, TotalUS: total})
	return nil
}

func (p *stormBarrier) summarize() {
	p.SnapshotUS = p.End.Sub(p.Start).Microseconds()
	values := make([]int64, 0, len(p.Rows))
	for _, r := range p.Rows {
		values = append(values, (r.BeforeUS+r.AfterUS)/1000)
	}
	if len(values) > 0 {
		p.ExcludingWait = summarize(values)
	}
}

func (p *stormBarrier) report() string {
	if p == nil || len(p.Rows) == 0 {
		return ""
	}
	return fmt.Sprintf("\nPG snapshot (%s) took %.1f ms. New turn ACK P50/P99 excluding each turn's barrier wait was %d/%d ms. The excluded interval can overlap other work.\n", p.SnapshotPhase, float64(p.SnapshotUS)/1000, p.ExcludingWait.P50MS, p.ExcludingWait.P99MS)
}
