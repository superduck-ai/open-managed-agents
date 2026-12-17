package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
)

var infraCases = []string{"pg-restart", "nats-election", "redis-unavailable"}

type infraProof struct {
	Quorum                           *quorumProof     `json:",omitempty"`
	StreamFull                       *streamFullProof `json:",omitempty"`
	PGFailover                       *pgFailoverProof `json:",omitempty"`
	Combined                         *combinedProof   `json:",omitempty"`
	Elected                          time.Time
	OldLeader, NewLeader             string
	BeforePG, AfterPG                int
	Down, RestartRequested, Restored time.Time
	FirstEpoch, FinalEpoch           int64
	Claims, Commits, Conflicts       int
	Completed                        time.Time
	DuringOutage                     bool
}

func (b *bench) restartService(ctx context.Context, t *trial) error {

	p := t.infra
	name, port := "postgres", "5432"
	var err error
	if t.Fault == "redis-unavailable" {
		name, port = "redis", "6379"
	} else if p.BeforePG, err = b.pg(ctx, boot); err != nil {
		return err
	}
	link := b.services[name]
	var client *redis.Client
	if name == "redis" {
		client = redis.NewClient(&redis.Options{Addr: link.addr(), MaxRetries: -1, ReadTimeout: time.Second})
		defer client.Close()
		if err = client.Ping(ctx).Err(); err != nil {
			return err
		}
	}
	if _, err = b.compose(ctx, "stop", "-t", "5", name); err != nil {
		return err
	}
	stopped, err := b.compose(ctx, "ps", "--status", "exited", "--services", name)
	if err != nil || stopped != name {
		return errors.Join(err, fmt.Errorf("unconfirmed stop of %s", name))
	}
	p.Down = time.Now()
	t.confirm(p.Down)
	b.sim.log.add("faults", t.ID, name+" stopped")
	link.cut()
	if name == "redis" {
		if client.Ping(ctx).Err() == nil {
			return errors.New("Redis still available")
		}
		t.release()
		bounded, cancel := context.WithTimeout(ctx, 20*time.Second)
		err = b.canary(bounded, t, 0)
		cancel()
		if err != nil {
			return fmt.Errorf("during Redis outage: %w", err)
		}
		p.DuringOutage = true
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Until(p.Down.Add(6 * time.Second))):
	}
	p.RestartRequested = time.Now()
	if err = b.startService(ctx, name, port); err != nil {
		return err
	}
	if name == "postgres" {
		if p.AfterPG, err = b.pg(ctx, boot); err != nil || p.AfterPG <= p.BeforePG {
			return errors.Join(err, errors.New("no new PG postmaster"))
		}
	} else if err = poll(ctx, 10*time.Second, func() (bool, error) { return client.Ping(ctx).Err() == nil, nil }); err != nil {
		return err
	}
	p.Restored = time.Now()
	if b.resumeLoad != nil {
		b.resumeLoad()
	}
	b.sim.log.add("faults", t.ID, name+" ready")
	return b.canary(ctx, t, 1)
}

func (b *bench) startService(ctx context.Context, name, port string) error {
	if _, err := b.compose(ctx, "start", "--wait", "--wait-timeout", "45", name); err != nil {
		return err
	}
	target, err := b.compose(ctx, "port", name, port)
	if err != nil || !strings.HasPrefix(target, "127.0.0.1:") {
		return errors.Join(err, errors.New("missing local service port"))
	}
	if name == "redis" && (b.strategy == combinedStrategy || b.strategy == redisOutage || redisCrashFault(b.strategy)) {
		size, e := b.compose(ctx, "exec", "-T", "redis", "redis-cli", "DBSIZE")
		if e != nil || size != "0" {
			return errors.Join(e, fmt.Errorf("expected empty Redis before reconnect, got %q", size))
		}
	}
	link := b.services[name]
	link.mu.Lock()
	link.target = target
	link.mu.Unlock()
	link.heal()
	return nil
}

func (t *trial) verifyWriter(first probe.Event) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	p := t.infra
	last := first
	var blocks []probe.Event
	p.FirstEpoch = first.Lease.Epoch
	for _, e := range t.eventsSeen {
		if e.Lease.Ref != first.Lease.Ref {
			continue
		}
		switch e.Point {
		case "busy":
			if e.RemainingMS > 0 {
				blocks = append(blocks, e)
			}
		case "claim":
			if p.Claims == 0 && (e.PID != first.PID || e.Lease != first.Lease || e.Delivery != first.Delivery) {
				return errors.New("wrong first claim")
			}
			if e.Lease.CodeSessionUUID != first.Lease.CodeSessionUUID {
				return errors.New("changed code session")
			}
			for _, block := range blocks {
				if err := verifyLeaseBlock(last, block, e); err != nil {
					return err
				}
				p.Conflicts++
			}
			blocks = nil
			if p.Commits > 0 || p.Claims > 0 && (!nextDelivery(last, e) || e.Lease.Epoch <= last.Lease.Epoch) {
				return errors.New("invalid infrastructure reclaim")
			}
			last = e
			p.Claims++
		case "model-commit":
			if p.Claims == 0 || e.PID != last.PID || e.Lease != last.Lease {
				return errors.New("wrong infrastructure writer")
			}
			p.Commits++
		}
	}
	p.FinalEpoch = last.Lease.Epoch
	if p.Commits != 1 {
		return fmt.Errorf("got %d model commits", p.Commits)
	}
	return nil
}

func (p *infraProof) valid(fault string) bool {
	if p == nil || p.Claims < 1 || p.Commits != 1 || p.FirstEpoch < 1 || p.FinalEpoch < p.FirstEpoch || p.Completed.IsZero() || p.Restored.IsZero() {
		return false
	}
	if fault == "nats-election" {
		return p.OldLeader != "" && p.NewLeader != "" && p.OldLeader != p.NewLeader
	}
	if p.Down.IsZero() || p.RestartRequested.Sub(p.Down) < 6*time.Second || p.Restored.Before(p.RestartRequested) {
		return false
	}
	return p.validOutageFault(fault)
}

func (p *infraProof) validOutageFault(fault string) bool {
	switch {
	case fault == quorumFault:
		return p.validQuorum()
	case fault == streamFullFault:
		return p.validStreamFull()
	case fault == pgFailoverFault:
		return p.validPGFailover()
	case slices.Contains(combinedCases, fault):
		return p.validCombined(fault)
	case fault == "nats-kill":
		return p.OldLeader != "" && p.NewLeader != "" && p.OldLeader != p.NewLeader && p.DuringOutage && p.Elected.After(p.Down) && p.Elected.Before(p.RestartRequested)
	case fault == "pg-restart":
		return p.Claims == 2 && p.FinalEpoch > p.FirstEpoch && p.BeforePG > 0 && p.AfterPG > p.BeforePG && p.Completed.After(p.RestartRequested)
	default:
		return fault == "redis-unavailable" && p.DuringOutage && p.Completed.After(p.Down) && p.Completed.Before(p.RestartRequested)
	}
}

func (s *suite) checkInfra() error {
	if len(s.Results) != len(infraCases) || s.ConvergedAt == nil {
		return errors.New("incomplete infrastructure run")
	}
	for i, r := range s.Results {
		want := 1
		if r.Fault == "redis-unavailable" {
			want++
		}
		if r.Fault != infraCases[i] || !r.Infra.valid(r.Fault) || len(r.CanaryMS) != want {
			return fmt.Errorf("missing infrastructure proof for %s", r.Fault)
		}
	}
	return nil
}

func (s *suite) infraReport() string {
	if s.Profile != "infra" {
		return ""
	}
	out := "\n| Fault | Restart or election | Epoch | Commits | Independent sessions (ms) | Injection to verification (ms) |\n|---|---|---|---|---|---|\n"
	for _, r := range s.Results {
		p := r.Infra
		if p == nil {
			continue
		}
		change := p.OldLeader + " → " + p.NewLeader
		if !p.Down.IsZero() && !p.Restored.IsZero() {
			change = p.Restored.Sub(p.Down).Round(time.Millisecond).String()
		}
		out += fmt.Sprintf("| %s | %s | %d → %d | %d | %v | %d |\n", r.Fault, change, p.FirstEpoch, p.FinalEpoch, p.Commits, r.CanaryMS, r.RecoveryMS)
	}
	return out
}
