package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
)

const (
	combinedStrategy = "combined"
	combinedExpiry   = "combined-expiry"
	pgFirst          = "combined-pg-first"
	natsFirst        = "combined-nats-first"
	boot             = "SELECT (EXTRACT(EPOCH FROM pg_postmaster_start_time())*1000)::bigint"
)

var combinedCases = []string{pgFirst, natsFirst, combinedExpiry}

type combinedProof struct {
	Killed, Pending, Reconnected               time.Time
	RedisDown, NATSDown, PGUp, NATSUp, RedisUp time.Time
	Disconnected, Rejected, Buffered           int
}

func (s *suite) combined() bool { return s.Profile == "infra-load" && s.Strategy == combinedStrategy }

func (p *infraProof) validCombined(fault string) bool {
	c := p.Combined
	if c == nil || p.RestartRequested.Sub(p.Down) < 10*time.Second || c.RedisDown.IsZero() || !c.NATSDown.After(c.RedisDown) || !p.Down.After(c.NATSDown) || c.Disconnected == 0 || c.Rejected == 0 || c.Buffered == 0 {
		return false
	}
	if fault == combinedExpiry && (!c.Killed.After(p.Down) || !c.Killed.Before(p.RestartRequested) || !c.Pending.After(c.PGUp) || !c.Pending.Before(c.Reconnected) || p.Claims != 2) {
		return false
	}
	if fault != natsFirst && !c.Reconnected.After(c.PGUp) {
		return false
	}
	if !c.Reconnected.After(p.RestartRequested) || c.NATSUp.Before(c.Reconnected) {
		return false
	}
	first, last := c.PGUp, c.NATSUp
	if fault == natsFirst {
		first, last = last, first
	}
	return first.After(p.RestartRequested) && last.After(first) && c.RedisUp.After(last) && p.Restored.Equal(c.RedisUp) && p.BeforePG > 0 && p.AfterPG > p.BeforePG && p.FinalEpoch > p.FirstEpoch && p.Completed.After(last)
}

func waitCombined(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

func (b *bench) combinedOutage(ctx context.Context, t *trial, owner probe.Event) error {
	p := t.infra
	c := &combinedProof{}
	p.Combined = c
	var err error
	if p.BeforePG, err = b.pg(ctx, boot); err != nil {
		return err
	}
	client := b.redisClient()
	defer client.Close()
	redisWindow := &redisOutageReport{}
	if err = b.stopRedis(ctx, redisWindow, client); err != nil {
		return err
	}
	c.RedisDown = redisWindow.Down
	for _, name := range []string{"nats1", "nats2", "nats3"} {
		c.Disconnected += b.services[name].cut()
	}
	c.NATSDown = time.Now()
	b.sim.log.add("faults", t.ID, "NATS clients isolated")
	if err = waitCombined(ctx, 3*time.Second); err != nil {
		return err
	}
	if _, err = b.compose(ctx, "stop", "-t", "5", "postgres"); err != nil {
		return err
	}
	stopped, err := b.compose(ctx, "ps", "--status", "exited", "--services", "postgres")
	if err != nil || stopped != "postgres" {
		return errors.Join(err, errors.New("PG stop unconfirmed"))
	}
	b.services["postgres"].cut()
	p.Down = time.Now()
	t.confirm(p.Down)
	var steps []replacement
	if t.Fault == combinedExpiry {
		if owner.Route != "direct" || owner.StreamSequence != 0 || b.children[owner.PID] == nil || b.children[owner.PID].name != "w1" {
			return errors.New("missing direct w1 owner")
		}
		steps = []replacement{{Name: "w1", Old: owner.PID}}
		if err = b.killWave(ctx, t, steps); err != nil {
			return err
		}
		c.Killed = steps[0].Exit
	}
	b.sim.log.add("faults", t.ID, "all three offline")
	if err = waitCombined(ctx, 10*time.Second); err != nil {
		return err
	}
	if client.Ping(ctx).Err() == nil {
		return errors.New("redis recovered early")
	}
	p.RestartRequested = time.Now()
	if err = b.restoreCombined(ctx, t, owner); err != nil {
		return err
	}
	if err = b.canary(ctx, t, 0); err != nil {
		return fmt.Errorf("global canary before Redis recovery: %w", err)
	}
	if err = b.startService(ctx, "redis", "6379"); err != nil {
		return err
	}
	if err = poll(ctx, 10*time.Second, func() (bool, error) { return client.Ping(ctx).Err() == nil, nil }); err != nil {
		return err
	}
	c.RedisUp = time.Now()
	p.Restored = c.RedisUp
	if len(steps) > 0 {
		if err = b.restoreWave(ctx, steps); err != nil {
			return err
		}
	}
	b.resumeLoad()
	return nil
}

func (b *bench) restoreCombined(ctx context.Context, t *trial, owner probe.Event) error {
	p := t.infra
	c := p.Combined
	pg := func() error {
		if err := b.startService(ctx, "postgres", "5432"); err != nil {
			return err
		}
		var err error
		p.AfterPG, err = b.pg(ctx, boot)
		c.PGUp = time.Now()
		return err
	}
	nats := func() error {
		c.Reconnected = time.Now()
		for _, name := range []string{"nats1", "nats2", "nats3"} {
			link := b.services[name]
			c.Rejected += link.denied()
			link.heal()
		}
		if err := poll(ctx, 10*time.Second, func() (bool, error) {
			query, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
			defer cancel()
			_, err := b.stream.Info(query)
			return err == nil, nil
		}); err != nil {
			return err
		}
		c.NATSUp = time.Now()
		return nil
	}
	first, second := pg, nats
	if t.Fault == natsFirst {
		first, second = second, first
	}
	if err := first(); err != nil {
		return err
	}
	if err := waitCombined(ctx, 2*time.Second); err != nil {
		return err
	}
	if t.Fault == combinedExpiry {
		if err := b.awaitPending(ctx, owner, &c.Pending); err != nil {
			return err
		}
	}
	return second()
}

func (c *combinedProof) bufferedReceipt(r outageRequest, pgDown time.Time) bool {
	return c != nil && r.Start.After(c.NATSDown) && r.Accepted.Before(pgDown) && r.Completed.After(c.Reconnected)
}

func (b *bench) awaitPending(ctx context.Context, owner probe.Event, pending *time.Time) error {
	if err := poll(ctx, 45*time.Second, func() (bool, error) {
		state, epoch, err := b.database.HarnessTurnStateAndEpoch(ctx, owner.Lease.Ref)
		return state == "pending" && epoch == owner.Lease.Epoch, err
	}); err != nil {
		return fmt.Errorf("waiting for expired owner to become pending before NATS recovery: %w", err)
	}
	*pending = time.Now()
	if err := waitCombined(ctx, 2*time.Second); err != nil {
		return err
	}
	state, epoch, err := b.database.HarnessTurnStateAndEpoch(ctx, owner.Lease.Ref)
	if err != nil || state != "pending" || epoch != owner.Lease.Epoch {
		return errors.Join(err, errors.New("recovery changed during NATS isolation"))
	}
	return nil
}
