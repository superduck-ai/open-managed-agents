package main

import (
	"context"
	"errors"
	"time"
)

const stickyStall = "sticky-stall"

type pgStall struct {
	Start, End time.Time
	Writes     int64
}

func (b *bench) stallPG(ctx context.Context, p *localityReport) error {
	link := b.services["postgres"]
	defer link.releaseReplies()
	for round := 2; round < p.Rounds-1; round++ {
		due := p.Start.Add(time.Second*time.Duration(round*p.Sessions)/time.Duration(p.Rate) + 500*time.Millisecond)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Until(due)):
		}
		gate := link.blockReplies(stickyStall)
		w := pgStall{Start: time.Now()}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
		w.End = time.Now()
		link.releaseReplies()
		w.Writes = gate.blocks.Load()
		if w.Writes == 0 {
			return errors.New("no PG response held")
		}
		p.Stalls = append(p.Stalls, w)
		b.sim.log.add("faults", stickyStall, w)
	}
	return nil
}
