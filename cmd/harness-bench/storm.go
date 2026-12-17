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

const (
	stormProfile = "storm"
	stormSize    = 80
	stormFresh   = 13
	stormLimit   = 51
)

type stormProof struct {
	Barrier                         *stormBarrier `json:"barrier,omitempty"`
	Work                            workEvidence  `json:"work"`
	NewTransactions                 txEvidence    `json:"new_transactions"`
	Waits                           waitEvidence
	Holds                           holdSummary `json:"holds"`
	Pressure                        bool
	RecoveryPool                    []recoveryPool `json:"recovery_pool,omitempty"`
	DirectFallbacks                 int            `json:"direct_fallbacks"`
	FixedRPS                        int            `json:"fixed_rps,omitempty"`
	Load                            []stormWindow  `json:"load,omitempty"`
	Victims                         []replacement
	Survivor                        int
	Held, Recovered                 int
	Pending, AckPending             uint64
	SaturatedMS, DrainMS, LastAckMS int64
	NewClaim, NewAck, Takeover      sample
	PG                              pgActivity
}

func (p *stormProof) validLoadEvidence(rate int, pressure bool) bool {
	return p != nil && p.FixedRPS == rate && p.Pressure == pressure && validStormLoad(p.Load, rate, pressure) && p.validRecoveryPool() && p.Holds.Peak > 0 && p.NewTransactions.Count == p.NewAck.Count && p.Holds.Transactions.Count == stormSize && p.Waits.Samples > 0
}

func (p *stormProof) validProfile(profile string, rate int, pressure bool) bool {
	want := stormFresh
	if profile == stormLoadProfile {
		want = stormLoadCount(rate, pressure)
		if !p.validLoadEvidence(rate, pressure) {
			return false
		}
	}
	if p == nil || len(p.Victims) != 2 || p.Survivor <= 0 || p.PG.PGConnections <= 0 {
		return false
	}
	for _, v := range p.Victims {
		if v.Old <= 0 || v.Old == p.Survivor || v.New <= 0 || v.New == v.Old || v.Signal.IsZero() || v.Exit.Before(v.Signal) || v.Ready.Before(v.Exit) {
			return false
		}
	}
	return p.Held == stormLimit && p.Pending+p.AckPending == stormSize && p.AckPending >= stormLimit &&
		p.Recovered == stormSize && p.NewClaim.Count == want && p.NewAck.Count == want &&
		p.Takeover.Count == stormSize && p.SaturatedMS > 0 && p.LastAckMS >= p.SaturatedMS && p.DrainMS > 0
}

type stormTurn struct {
	*trial
	session            db.Session
	id                 string
	sent               time.Time
	partial, unblocked time.Time
	fallback           bool
}

func stormParallel(turns []*stormTurn, fn func(int, *stormTurn) error) error {
	var group errgroup.Group
	group.SetLimit(16)
	for i, r := range turns {
		group.Go(func() error {
			if err := fn(i, r); err != nil {
				return fmt.Errorf("turn %d: %w", i, err)
			}
			return nil
		})
	}
	return group.Wait()
}

func (b *bench) prepareStorm(ctx context.Context, r *stormTurn) error {
	session, err := b.session(ctx, b.agent, "")
	if err != nil {
		return err
	}
	r.session = session
	b.sim.active.Store(session.UUID, r.trial)
	b.sim.active.Store(r.ID, r.trial)
	return nil
}

func (b *bench) submitStorm(ctx context.Context, turns []*stormTurn, victims []replacement) error {
	return stormParallel(turns, func(i int, r *stormTurn) error {
		err := b.prepareStorm(ctx, r)
		if err != nil {
			return err
		}
		session := r.session
		if len(victims) > 0 {
			r.pauseDirect.Store(true)
			if err = b.pinCacheOwner(ctx, r.trial, session.UUID, victims[i%2].Name); err != nil {
				return err
			}
		}
		r.sent = time.Now()
		r.id, err = b.submit(ctx, "/v1/sessions/"+session.ExternalID, r.Inputs[0])
		if err != nil {
			return err
		}
		if len(victims) == 0 {
			return nil
		}
		claim, err := r.wait(ctx, "claim", 10*time.Second)
		if err != nil || claim.Route != "direct" || claim.PID != victims[i%2].Old || claim.Lease.Epoch <= 0 {
			return errors.Join(err, errors.New("missing direct owner"))
		}
		return nil
	})
}

func stormHeld(turns []*stormTurn) int {
	n := 0
	for _, r := range turns {
		if r.attempts.Load() > 0 {
			n++
		}
	}
	return n
}

func (b *bench) stormPressure(ctx context.Context, p *stormProof, old, fresh []*stormTurn, exit time.Time) error {
	consumer, err := b.js.Consumer(ctx, harnessworker.ResumesStreamName, harnessworker.ResumesConsumerName)
	if err != nil {
		return err
	}
	err = poll(ctx, 55*time.Second, func() (bool, error) {
		p.Held = stormHeld(old)
		if quotaFault(b.strategy) {
			return p.Held >= stormLimit, nil
		}
		if p.Held > stormLimit {
			return false, errors.New("resume quota exceeded")
		}
		if p.Held < stormLimit {
			return false, nil
		}
		info, err := consumer.Info(ctx)
		if err != nil {
			return false, err
		}
		p.Pending, p.AckPending = info.NumPending, uint64(info.NumAckPending)
		return p.Pending+p.AckPending == stormSize, nil
	})
	if err != nil {
		return fmt.Errorf("saturation held=%d pending=%d ack_pending=%d: %w", p.Held, p.Pending, p.AckPending, err)
	}
	if quotaFault(b.strategy) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
		}
		info, e := consumer.Info(ctx)
		if e != nil {
			return e
		}
		p.Pending, p.AckPending = info.NumPending, uint64(info.NumAckPending)
		p.Held = stormHeld(old)
	}
	p.SaturatedMS = time.Since(exit).Milliseconds()
	fmt.Println("saturated", p.Held, p.Pending, p.AckPending)
	if fresh[0].Fault == stormLoadProfile {
		return b.loadStorm(ctx, p, old, fresh)
	}
	if err = b.submitStorm(ctx, fresh, nil); err != nil {
		return err
	}
	if quotaFault(b.strategy) {
		if err = b.probeStormQuota(ctx, p, old, fresh); err != nil {
			return err
		}
	}
	if err = stormParallel(fresh, func(_ int, r *stormTurn) error {
		event, err := r.wait(ctx, "partial", 10*time.Second)
		r.partial = event.At
		return err
	}); err != nil {
		return fmt.Errorf("reserved slots: old=%d new=%d: %w", stormHeld(old), stormHeld(fresh), err)
	}
	if p.Barrier.SnapshotPhase == snapshotInBarrier {
		if err = b.sampleStormPG(ctx, p); err != nil {
			return err
		}
	}
	for _, r := range fresh {
		r.unblocked = time.Now()
		r.release()
	}
	if err = waitStormAcks(ctx, fresh); err != nil {
		return err
	}
	if p.Barrier.SnapshotPhase == snapshotAfterAck {
		if err = b.sampleStormPG(ctx, p); err != nil {
			return err
		}
	}
	if stormHeld(old) != stormLimit {
		return errors.New("resume quota changed while held")
	}
	return nil
}

func waitStormAcks(ctx context.Context, turns []*stormTurn) error {
	return stormParallel(turns, func(_ int, r *stormTurn) error {
		_, err := r.wait(ctx, "global-ack", 15*time.Second)
		return err
	})
}

func (b *bench) identifyStormWorkers(p *stormProof) error {
	for _, name := range []string{"w1", "w2", "w3"} {
		state, e := b.runtime(name)
		if e != nil || b.children[state.PID] == nil {
			return errors.Join(e, errors.New("worker missing"))
		}
		if name == "w3" {
			p.Survivor = state.PID
		} else {
			p.Victims = append(p.Victims, replacement{Name: name, Old: state.PID})
		}
	}
	return nil
}

func (b *bench) runStorm(ctx context.Context, s *suite) (err error) {
	plan := s.Tasks[0]
	p := &stormProof{FixedRPS: s.Rate, Pressure: s.StormPressure}
	if !b.stormLoad {
		p.Barrier = &stormBarrier{SnapshotPhase: snapshotAfterAck}
		if s.StormSnapshotInBarrier {
			p.Barrier.SnapshotPhase = snapshotInBarrier
		}
	}
	started := time.Now()
	defer func() {
		result := outcome{ID: plan.ID, Fault: plan.Fault, Storm: p, DurationMS: time.Since(started).Milliseconds(), RecoveryMS: p.LastAckMS, Hit: err == nil}
		if err != nil {
			result.Failure = err.Error()
		}
		s.Results = append(s.Results, result)
	}()
	count := stormFresh
	if b.stormLoad {
		count = stormLoadCount(s.Rate, s.StormPressure)
	}
	turns := make([]*stormTurn, stormSize+count)
	for i := range turns {
		r := &stormTurn{trial: newTrial(task(fmt.Sprintf("%s%02x", plan.ID, i), stormProfile, 1))}
		if i >= stormSize && b.stormLoad {
			r.Fault = stormLoadProfile
			r.release()
		}
		if s.StormPressure && i < stormSize {
			r.longBarrier = true
		}
		turns[i] = r
		defer func() {
			r.release()
			if err == nil {
				b.sim.active.Delete(r.session.UUID)
				b.sim.active.Delete(r.ID)
			}
		}()
	}
	old, fresh := turns[:stormSize], turns[stormSize:]
	if b.stormLoad {
		if err = stormParallel(fresh, func(_ int, r *stormTurn) error { return b.prepareStorm(ctx, r) }); err != nil {
			return err
		}
	}
	if err = b.identifyStormWorkers(p); err != nil {
		return err
	}
	if err = b.submitStorm(ctx, old, p.Victims); err != nil {
		return err
	}
	if quotaFault(b.strategy) {
		if err = poll(ctx, 5*time.Second, func() (bool, error) { return checkStormFallbacks(old, b.strategy) }); err != nil {
			return fmt.Errorf("missing global fallback: %w", err)
		}
	}
	if stormHeld(old) != 0 {
		return errors.New("model started before crash")
	}
	victims := []*process{b.children[p.Victims[0].Old], b.children[p.Victims[1].Old]}
	if err = b.killWave(ctx, old[0].trial, p.Victims); err != nil {
		return err
	}
	exit := p.Victims[1].Exit
	fmt.Println("confirmed SIGKILL", stormSize)
	if b.strategy == confirmedExit {
		if err = b.reclaimExited(ctx, victims, stormSize/2); err != nil {
			return err
		}
		b.sim.log.add("faults", plan.ID, "80 exit compensations applied once")
	}
	if err = b.stormPressure(ctx, p, old, fresh, exit); err != nil {
		return errors.Join(err, p.checkScans(fresh, s.Strategy))
	}
	return b.releaseStorm(ctx, p, turns, exit)
}

func (b *bench) releaseStorm(ctx context.Context, p *stormProof, turns []*stormTurn, exit time.Time) error {
	old := turns[:stormSize]
	sampleCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	monitor, err := b.startWaitProbe(sampleCtx)
	if err != nil {
		return err
	}
	released := time.Now()
	for _, r := range old {
		r.release()
	}
	if err = waitStormAcks(ctx, old); err != nil {
		return err
	}
	if err = poll(ctx, 10*time.Second, func() (bool, error) {
		info, e := b.queues[0].Info(ctx)
		if e != nil {
			return false, e
		}
		return info.State.Msgs == 0, nil
	}); err != nil {
		return err
	}
	drained := time.Now()
	p.DrainMS = drained.Sub(released).Milliseconds()
	if err = b.restoreWave(ctx, p.Victims); err != nil {
		return err
	}
	if err = b.drain(ctx); err != nil {
		return err
	}
	if err = stormParallel(turns, func(_ int, r *stormTurn) error { return b.verify(ctx, r.trial, r.session, []string{r.id}) }); err != nil {
		return err
	}
	if err = p.audit(turns, exit, released); err != nil {
		return err
	}
	if b.stormLoad {
		if err = b.finishWaitProbe(monitor, &p.Waits, released, drained); err != nil {
			return err
		}
		windows := recoveryWindows(p.Load[len(p.Load)-1].End, released, drained)
		if err = b.readPool(p.Survivor, windows, p); err != nil {
			return err
		}
		return errors.Join(p.recordRecoveryPool(windows), p.checkScans(turns[stormSize:], b.strategy))
	}
	return nil
}

func (r *stormTurn) audit(survivor int, old bool, exit, released time.Time) (probe.Event, time.Time, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	events := acceptedEvents{}
	for _, e := range r.eventsSeen {
		events[e.Point] = append(events[e.Point], e)
	}
	claim, commit, ack := events.one("claim"), events.one("model-commit"), events.one("global-ack")
	if old {
		claims := events["claim"]
		if len(claims) != 2 || claims[0].Route != "direct" || !stormDirectEvidence(events, claims[0]) || !isTakeover(claims[0], claims[1]) || claims[1].At.Before(exit) || commit.At.Before(released) {
			return claim, ack.At, errors.New("invalid direct recovery")
		}
		r.fallback = len(events["accepted"]) == 0
		claim = claims[1]
	} else if claim.ResumeKind != "" || !ack.At.Before(released) {
		return claim, ack.At, errors.New("new turn did not finish under pressure")
	}
	if !validStormWriter(claim, commit, ack, survivor, r.finalTurn, r.sent) || r.attempts.Load() != 1 {
		return claim, ack.At, errors.New("invalid global writer, model count or ACK")
	}
	return claim, ack.At, nil
}

func validStormWriter(claim, commit, ack probe.Event, survivor int, turn string, sent time.Time) bool {
	return claim.PID == survivor && claim.Route == "global" && claim.Delivery == 1 && claim.StreamSequence > 0 &&
		claim.Lease.Ref.UUID == turn && claim.Lease.Epoch > 0 && !claim.At.Before(sent) &&
		commit.Lease == claim.Lease && commit.PID == survivor && !commit.At.Before(claim.At) &&
		ack.PID == survivor && ack.Lease.Ref.UUID == turn && !ack.At.Before(commit.At)
}

func (p *stormProof) audit(turns []*stormTurn, exit, released time.Time) error {
	var claims, acks, takeovers []int64
	held := 0
	for i, r := range turns {
		claim, ack, err := r.audit(p.Survivor, i < stormSize, exit, released)
		if err != nil {
			return fmt.Errorf("%s: %w", r.ID, err)
		}
		if i < stormSize {
			if claim.At.Before(released) {
				held++
			}
			if r.fallback {
				p.DirectFallbacks++
			}
			p.Recovered++
			p.LastAckMS = max(p.LastAckMS, ack.Sub(exit).Milliseconds())
			takeovers = append(takeovers, claim.At.Sub(exit).Milliseconds())
		} else {
			if r.Fault == stormProfile {
				if err := p.Barrier.record(r, ack); err != nil {
					return fmt.Errorf("%s: %w", r.ID, err)
				}
			}
			claims = append(claims, claim.At.Sub(r.sent).Milliseconds())
			acks = append(acks, ack.Sub(r.sent).Milliseconds())
		}
	}
	if held != stormLimit {
		return fmt.Errorf("recovery claims before release=%d", held)
	}
	if p.Barrier != nil {
		p.Barrier.summarize()
	}
	p.NewClaim, p.NewAck, p.Takeover = summarize(claims), summarize(acks), summarize(takeovers)
	return nil
}

func (s *suite) stormProfileEnabled() bool {
	return s.Profile == stormProfile || s.Profile == stormLoadProfile
}

func (s *suite) stormReport() string {
	if !s.stormProfileEnabled() || len(s.Results) != 1 || s.Results[0].Storm == nil {
		return ""
	}
	p := s.Results[0].Storm
	routes := fmt.Sprintf("\nDirect claims with confirmed global fallback: %d.\n", p.DirectFallbacks)
	if s.Profile == stormLoadProfile {
		return routes + p.loadReport()
	}
	return routes + fmt.Sprintf("\n### Recovery storm\n\n%d recovered, %d held at the model barrier, %d pending and %d awaiting ACK. PG snapshot %d clients, %d lock waits.\n\nNew turns %d, submit to claim P50/P99 %d/%d ms, submit to ACK P50/P99 %d/%d ms including barrier. Recovery claim P50/P99 %d/%d ms from second exit. Release to empty resume stream %d ms, last recovery ACK %d ms from second exit.\n", p.Recovered, p.Held, p.Pending, p.AckPending, p.PG.PGConnections, p.PG.PGLockWait, p.NewAck.Count, p.NewClaim.P50MS, p.NewClaim.P99MS, p.NewAck.P50MS, p.NewAck.P99MS, p.Takeover.P50MS, p.Takeover.P99MS, p.DrainMS, p.LastAckMS) + p.Barrier.report()
}

func stormDirectEvidence(events acceptedEvents, first probe.Event) bool {
	if len(events["accepted"]) != 0 {
		return events.one("accepted").Lease.Ref.UUID == first.Lease.Ref.UUID
	}
	published, settled := events.one("F02"), events.one("settled")
	if published.Lease.Ref.UUID != first.Lease.Ref.UUID || settled.Lease.Ref != first.Lease.Ref || settled.Route != "global" || settled.ResumeKind != "" || settled.StreamSequence == 0 || settled.Delivery == 0 || settled.At.Before(published.At) || settled.At.Before(first.At) {
		return false
	}
	if settled.Failure != "invalid_state" && settled.SettledState != "completed" && settled.SettledState != "recovery_scheduled" {
		return false
	}
	busy := events["busy"]
	if uint64(len(busy))+1 != settled.Delivery {
		return false
	}
	for i, e := range busy {
		if e.Lease.Ref != first.Lease.Ref || e.Delivery != uint64(i)+1 || e.StreamSequence != settled.StreamSequence || e.Route != "global" || e.ResumeKind != "" || e.RemainingMS <= 0 || e.At.After(settled.At) || (e.Failure != "model_lease_held" && e.Failure != "turn_lease_held") {
			return false
		}
	}
	return true
}
