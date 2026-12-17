package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/harnessworker"
	"golang.org/x/sync/errgroup"
)

const redisCrash = "redis-crash"
const redisColdStart = "redis-cold-start"

func redisCrashFault(strategy string) bool {
	return strategy == redisCrash || strategy == redisColdStart
}

type redisCrashProof struct {
	ColdWorkers                        []replacement `json:",omitempty"`
	GlobalByPID                        map[int]int   `json:",omitempty"`
	Worker                             replacement
	Turn                               string
	Partial, Takeover, Fenced, Ack     time.Time
	Survivor, BeforeTakeover, AfterAck int
	OldEpoch, NewEpoch                 int64
	Swept, StreamSequence              uint64
	ModelCalls                         int32
}

func (c *redisCrashProof) markdown() string {
	if c == nil {
		return ""
	}
	cold := ""
	if len(c.ColdWorkers) > 0 {
		cold = fmt.Sprintf("\nCold workers ready in %.3f seconds after last exit. Offline global turns by PID %v.\n", c.Worker.Ready.Sub(c.ColdWorkers[len(c.ColdWorkers)-1].Exit).Seconds(), c.GlobalByPID)
	}
	return cold + fmt.Sprintf("\n### Redis outage with worker SIGKILL\n\nWorker %d to %d, epoch %d to %d. Swept %d, recovery stream sequence %d, model calls %d. Exit to takeover / ACK %.3f / %.3f seconds. Completed global load turns before takeover / after ACK %d / %d.\n", c.Worker.Old, c.Survivor, c.OldEpoch, c.NewEpoch, c.Swept, c.StreamSequence, c.ModelCalls, c.Takeover.Sub(c.Worker.Exit).Seconds(), c.Ack.Sub(c.Worker.Exit).Seconds(), c.BeforeTakeover, c.AfterAck)
}

func (b *bench) runRedisCrash(ctx context.Context, s *suite, load *localityLoad) error {
	p := s.Locality.Redis
	proof := &redisCrashProof{}
	p.Crash = proof
	if err := b.runLocalityRounds(ctx, s, load, 0, 2, s.Locality.Start, nil); err != nil {
		return err
	}
	c := b.redisClient()
	defer c.Close()
	var err error
	if p.Before, err = b.directory(ctx, c, load.sessions); err != nil {
		return err
	}
	r := &stormTurn{trial: newTrial(task(fmt.Sprintf("%016x00", s.Seed), stormProfile, 1))}
	defer r.release()
	old, err := b.startCrashVictim(ctx, r, proof)
	if err != nil {
		return err
	}
	if err = b.stopRedis(ctx, p, c); err != nil {
		return err
	}
	if err = b.crashRedisWorkers(ctx, r.trial, old.PID, proof); err != nil {
		return err
	}
	err = b.runLocalityRounds(ctx, s, load, 2, s.Rounds, time.Now(), func(run context.Context) error {
		g, run := errgroup.WithContext(run)
		g.Go(func() error { return b.holdRedis(run, p, c) })
		g.Go(func() error { return b.verifyCrashVictim(run, r, old, proof) })
		return g.Wait()
	})
	if err != nil {
		return err
	}
	proof.Swept = b.sim.swept.Load()
	if proof.Swept != 1 {
		return fmt.Errorf("expected one expired turn, got %d", proof.Swept)
	}
	if err = p.checkCrashLoad(load.rows); err != nil {
		return err
	}
	if b.strategy == redisColdStart {
		return p.checkColdWorkers(load.rows)
	}
	steps := []replacement{proof.Worker}
	if err = b.restoreWave(ctx, steps); err != nil {
		return err
	}
	proof.Worker = steps[0]
	return nil
}

func (b *bench) startCrashVictim(ctx context.Context, r *stormTurn, c *redisCrashProof) (probe.Event, error) {
	if err := b.prepareStorm(ctx, r); err != nil {
		return probe.Event{}, err
	}
	if err := b.pinCacheOwner(ctx, r.trial, r.session.UUID, "w1"); err != nil {
		return probe.Event{}, err
	}
	r.sent = time.Now()
	var err error
	r.id, err = b.submit(ctx, "/v1/sessions/"+r.session.ExternalID, r.Inputs[0])
	if err != nil {
		return probe.Event{}, err
	}
	old, err := r.wait(ctx, "claim", 10*time.Second)
	if err != nil || old.Route != "direct" || old.Delivery != 0 || old.StreamSequence != 0 || b.children[old.PID] == nil || b.children[old.PID].name != "w1" {
		return old, errors.Join(err, errors.New("expected direct w1 owner"))
	}
	partial, err := r.wait(ctx, "partial", 10*time.Second)
	if err != nil {
		return old, err
	}
	c.Partial, c.Turn, c.OldEpoch = partial.At, old.Lease.Ref.UUID, old.Lease.Epoch
	err = poll(ctx, 3*time.Second, func() (bool, error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		for _, e := range r.eventsSeen {
			if e.Point == "accepted" && e.Lease.Ref.UUID == c.Turn {
				return true, nil
			}
		}
		return false, nil
	})
	return old, err
}

func (b *bench) verifyCrashVictim(ctx context.Context, r *stormTurn, old probe.Event, c *redisCrashProof) error {
	next, err := r.redelivery(ctx, old, "claim")
	if err != nil || !recoveryWake(old, next) || b.children[next.PID] == nil {
		return errors.Join(err, errors.New("missing global recovery takeover"))
	}
	c.Takeover, c.Survivor, c.NewEpoch, c.StreamSequence = next.At, next.PID, next.Lease.Epoch, next.StreamSequence
	if _, err = r.wait(ctx, "partial", 10*time.Second); err != nil {
		return err
	}
	err = b.database.RenewHarnessTurn(ctx, db.HarnessTurnLease(old.Lease), time.Now().Add(harnessworker.TurnLeaseDuration))
	if !errors.Is(err, db.ErrWorkerEpochMismatch) {
		return fmt.Errorf("stale renewal was not fenced: %v", err)
	}
	c.Fenced = time.Now()
	b.sim.log.add("faults", r.ID, "stale renewal rejected")
	r.release()
	ack, err := r.wait(ctx, "global-ack", 10*time.Second)
	if err != nil {
		return err
	}
	c.Ack = ack.At
	if err = b.verify(ctx, r.trial, r.session, []string{r.id}); err != nil {
		return err
	}
	c.ModelCalls = r.attempts.Load()
	r.mu.Lock()
	defer r.mu.Unlock()
	events := acceptedEvents{}
	for _, e := range r.eventsSeen {
		events[e.Point] = append(events[e.Point], e)
	}
	if c.ModelCalls != 2 || len(events["claim"]) != 2 || len(events["F02"]) != 0 || events.one("accepted").Lease.Ref.UUID != c.Turn || r.finalEpoch != c.NewEpoch || !validStormWriter(next, events.one("model-commit"), events.one("global-ack"), c.Survivor, r.finalTurn, r.sent) || events.one("model-commit").At.Before(c.Fenced) {
		return errors.New("inconsistent combined crash writer evidence")
	}
	return nil
}

func (p *redisOutageReport) checkCrashLoad(rows []localityRow) error {
	c := p.Crash
	c.BeforeTakeover, c.AfterAck = 0, 0
	times := []time.Time{c.Partial, p.Down, c.Worker.Signal, c.Worker.Exit, c.Takeover, c.Fenced, c.Ack, p.Restart}
	for i := 1; i < len(times); i++ {
		if !times[i].After(times[i-1]) {
			return errors.New("combined crash outside Redis outage")
		}
	}
	for _, r := range rows {
		if r.Route != "global" || !r.Sent.After(c.Worker.Exit) || !r.End.Before(p.Restart) {
			continue
		}
		if r.End.Before(c.Takeover) {
			c.BeforeTakeover++
		}
		if r.Sent.After(c.Ack) {
			c.AfterAck++
		}
	}
	if c.BeforeTakeover == 0 || c.AfterAck == 0 {
		return errors.New("missing global traffic around recovery")
	}
	return nil
}
