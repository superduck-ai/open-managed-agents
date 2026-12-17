package main

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"golang.org/x/sync/errgroup"
)

const (
	apiFailoverProfile     = "api-failover"
	apiFailoverLoadSeconds = 45
)

type apiFailoverProof struct {
	PrimaryPID              int
	PeerPID                 int
	RestartedPID            int
	PrimaryExited           bool
	Down                    time.Time
	Restarted               time.Time
	OutboxPublisherPID      int
	OutboxTakenOver         bool
	OutboxTakeoverMS        int64
	SSEDisconnected         bool
	SSEBefore               int
	SSEAfter                int
	SSETotal                int
	DuringCanaryMS          int64
	AfterCanaryMS           int64
	PrimaryHandled          int
	PrimaryErrors           int
	PeerHandled             int
	CrossInstanceIdempotent int
	LoadRate                int
	LoadTotal               int
	LoadVerified            int
	LoadMissed              int
}

func (p *apiFailoverProof) valid() bool {
	if p == nil || p.PrimaryPID <= 0 || p.PeerPID <= 0 || p.RestartedPID <= 0 {
		return false
	}
	if p.PrimaryPID == p.PeerPID || p.PrimaryPID == p.RestartedPID || p.PeerPID == p.RestartedPID || !p.PrimaryExited {
		return false
	}
	if p.Down.IsZero() || !p.Restarted.After(p.Down) {
		return false
	}
	if !p.OutboxTakenOver || p.OutboxPublisherPID != p.PeerPID || p.OutboxTakeoverMS < 0 {
		return false
	}
	if !p.SSEDisconnected || p.SSEBefore <= 0 || p.SSEAfter <= 0 || p.SSETotal != p.SSEBefore+p.SSEAfter {
		return false
	}
	if p.DuringCanaryMS <= 0 || p.AfterCanaryMS <= 0 {
		return false
	}
	if p.PrimaryHandled <= 0 || p.PrimaryErrors <= 0 || p.PeerHandled <= 0 || p.CrossInstanceIdempotent <= 0 {
		return false
	}
	return p.LoadRate > 0 && p.LoadTotal == p.LoadRate*apiFailoverLoadSeconds && p.LoadVerified == p.LoadTotal && p.LoadMissed == 0
}

type apiFailoverLoadState struct {
	wg              sync.WaitGroup
	usePeer         atomic.Bool
	primaryHandled  atomic.Int32
	primaryErrors   atomic.Int32
	peerHandled     atomic.Int32
	crossIdempotent atomic.Int32
	verified        atomic.Int32
	missed          atomic.Int32
	errMu           sync.Mutex
	loadErr         error
}

func (s *apiFailoverLoadState) recordErr(err error) {
	if err == nil {
		return
	}
	s.errMu.Lock()
	s.loadErr = errors.Join(s.loadErr, err)
	s.errMu.Unlock()
}

func (s *apiFailoverLoadState) start(ctx context.Context, primary, peer *bench, sessions []db.Session, rate int, prefix string) {
	interval := time.Second / time.Duration(rate)
	start := time.Now()
	s.wg.Go(func() {
		var reqWG sync.WaitGroup
		for i, sess := range sessions {
			due := start.Add(time.Duration(i) * interval)
			select {
			case <-ctx.Done():
			case <-time.After(time.Until(due)):
			}
			if ctx.Err() != nil {
				break
			}
			reqWG.Go(func() {
				s.runOne(ctx, primary, peer, sess, fmt.Sprintf("a%s%04x", prefix, i))
			})
		}
		reqWG.Wait()
	})
}

func (s *apiFailoverLoadState) runOne(ctx context.Context, primary, peer *bench, sess db.Session, id string) {
	tr := newTrial(task(id, "baseline", 1))
	tr.release()
	primary.sim.active.Store(sess.UUID, tr)
	primary.sim.active.Store(id, tr)
	defer primary.sim.active.Delete(sess.UUID)
	defer primary.sim.active.Delete(id)
	path := "/v1/sessions/" + sess.ExternalID
	input := tr.Inputs[0]
	var receipt string
	var err error
	if !s.usePeer.Load() {
		receipt, err = primary.submit(ctx, path, input)
		if err != nil {
			s.primaryErrors.Add(1)
			receipt, err = peer.submit(ctx, path, input)
			if err != nil {
				s.missed.Add(1)
				s.recordErr(err)
				return
			}
			s.peerHandled.Add(1)
		} else {
			s.primaryHandled.Add(1)
			again, againErr := peer.submit(ctx, path, input)
			if againErr != nil || again != receipt {
				s.missed.Add(1)
				s.recordErr(errors.Join(againErr, errors.New("cross-instance idempotent receipt mismatch")))
				return
			}
			s.crossIdempotent.Add(1)
		}
	} else {
		receipt, err = peer.submit(ctx, path, input)
		if err != nil {
			s.missed.Add(1)
			s.recordErr(err)
			return
		}
		s.peerHandled.Add(1)
	}
	if err = peer.verify(ctx, tr, sess, []string{receipt}); err != nil {
		s.missed.Add(1)
		s.recordErr(err)
		return
	}
	s.verified.Add(1)
}

func (b *bench) findProcessPID(name string) int {
	for pid, p := range b.children {
		if p.name == name {
			return pid
		}
	}
	return 0
}

func awaitPeerOutbox(ctx context.Context, t *trial, peerPID int) (probe.Event, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for {
		select {
		case <-ctx.Done():
			return probe.Event{}, fmt.Errorf("waiting for peer outbox takeover: %w", ctx.Err())
		case e := <-t.events:
			if e.PID == peerPID && (e.Point == "F01" || e.Point == "F02" || e.Point == "accepted") {
				return e, nil
			}
		}
	}
}

func (b *bench) prepareFailoverSessions(ctx context.Context, loadTotal int, pID string) ([]db.Session, db.Session, *trial, db.Session, *trial, error) {
	loadSessions := make([]db.Session, loadTotal)
	var setup errgroup.Group
	setup.SetLimit(8)
	for i := range loadSessions {
		setup.Go(func() error {
			sess, err := b.session(ctx, b.agent, "")
			loadSessions[i] = sess
			return err
		})
	}
	if err := setup.Wait(); err != nil {
		return nil, db.Session{}, nil, db.Session{}, nil, err
	}
	sseSess, err := b.session(ctx, b.agent, "")
	if err != nil {
		return nil, db.Session{}, nil, db.Session{}, nil, err
	}
	sseID := fmt.Sprintf("b%s%012x", pID[:min(2, len(pID))], time.Now().UnixNano()&0xffffffffffff)
	sseTrial := newTrial(task(sseID, apiFailoverProfile, 3))
	b.sim.active.Store(sseSess.UUID, sseTrial)
	b.sim.active.Store(sseID, sseTrial)
	outboxSess, err := b.session(ctx, b.agent, "")
	if err != nil {
		return nil, db.Session{}, nil, db.Session{}, nil, err
	}
	outboxID := fmt.Sprintf("f%s%012x", pID[:min(2, len(pID))], time.Now().UnixNano()&0xffffffffffff)
	outboxTrial := newTrial(task(outboxID, "F01", 1))
	b.sim.active.Store(outboxSess.UUID, outboxTrial)
	b.sim.active.Store(outboxID, outboxTrial)
	return loadSessions, sseSess, sseTrial, outboxSess, outboxTrial, nil
}

func (b *bench) runAPIFailover(ctx context.Context, s *suite) error {
	if err := b.start(ctx, "peer"); err != nil {
		return err
	}
	p := s.Tasks[0]
	proof := &apiFailoverProof{
		PrimaryPID: b.findProcessPID("server"),
		PeerPID:    b.findProcessPID("peer"),
		LoadRate:   s.Rate,
		LoadTotal:  s.Rate * apiFailoverLoadSeconds,
	}
	if proof.PrimaryPID == 0 || proof.PeerPID == 0 {
		return errors.New("missing primary or peer API server process")
	}
	peerBench := *b
	peerBench.api.base = b.peerURL
	loadSessions, sseSess, sseTrial, outboxSess, outboxTrial, err := b.prepareFailoverSessions(ctx, proof.LoadTotal, p.ID)
	if err != nil {
		return err
	}
	defer b.cleanupFailoverTrials(sseSess, sseTrial, outboxSess, outboxTrial)
	ssePath := "/v1/sessions/" + sseSess.ExternalID
	rec1, anchor, err := b.runAPIFailoverTurn1(ctx, sseSess, sseTrial, ssePath)
	if err != nil {
		return err
	}
	sseIDs := []string{rec1}
	primaryFeed, err := b.openFeed(ctx, ssePath, anchor)
	if err != nil {
		return err
	}
	peerRefFeed, err := peerBench.openFeed(ctx, ssePath, anchor)
	if err != nil {
		return err
	}
	load := &apiFailoverLoadState{}
	load.start(ctx, b, &peerBench, loadSessions, s.Rate, p.ID)
	mainTrial := newTrial(p)
	phaseErr := b.executeAPIFailoverWindow(ctx, &peerBench, sseSess, sseTrial, outboxSess, outboxTrial, mainTrial, primaryFeed, peerRefFeed, anchor, &sseIDs, proof, load)
	load.wg.Wait()
	proof.PrimaryHandled = int(load.primaryHandled.Load())
	proof.PrimaryErrors = int(load.primaryErrors.Load())
	proof.PeerHandled = int(load.peerHandled.Load())
	proof.CrossInstanceIdempotent = int(load.crossIdempotent.Load())
	proof.LoadVerified = int(load.verified.Load())
	proof.LoadMissed = int(load.missed.Load())
	load.errMu.Lock()
	loadErr := load.loadErr
	load.errMu.Unlock()
	runErr := errors.Join(phaseErr, loadErr)
	r := outcome{
		ID:          p.ID,
		Fault:       apiFailoverProfile,
		APIFailover: proof,
		CanaryMS:    mainTrial.canaries,
		Hit:         runErr == nil && proof.valid(),
		DurationMS:  int64(proof.LoadTotal) * 1000 / int64(s.Rate),
		RecoveryMS:  proof.OutboxTakeoverMS,
	}
	if runErr != nil {
		r.Failure = runErr.Error()
	}
	s.Results = append(s.Results, r)
	return errors.Join(runErr, b.sample(ctx, s, p.ID), b.drain(ctx))
}

func (b *bench) cleanupFailoverTrials(sseSess db.Session, sseTrial *trial, outboxSess db.Session, outboxTrial *trial) {
	sseTrial.release()
	outboxTrial.release()
	b.sim.active.Delete(sseSess.UUID)
	b.sim.active.Delete(sseTrial.ID)
	b.sim.active.Delete(outboxSess.UUID)
	b.sim.active.Delete(outboxTrial.ID)
}

func (b *bench) runAPIFailoverTurn1(ctx context.Context, sseSess db.Session, sseTrial *trial, ssePath string) (string, string, error) {
	rec1, err := b.submit(ctx, ssePath, sseTrial.Inputs[0])
	if err != nil {
		return "", "", err
	}
	step1 := newTrial(plan{
		ID:       sseTrial.ID,
		Fault:    "baseline",
		Turns:    1,
		Inputs:   sseTrial.Inputs[:1],
		Expected: sseTrial.Expected[:1],
	})
	step1.release()
	if err = b.verify(ctx, step1, sseSess, []string{rec1}); err != nil {
		return "", "", err
	}
	history, err := b.eventHistory(ctx, ssePath)
	if err != nil || len(history) == 0 || history[len(history)-1].Type != "session.status_idle" {
		return "", "", errors.Join(err, errors.New("missing turn 1 idle anchor"))
	}
	return rec1, history[len(history)-1].ID, nil
}

func (b *bench) executeAPIFailoverWindow(
	ctx context.Context,
	peerBench *bench,
	sseSess db.Session,
	sseTrial *trial,
	outboxSess db.Session,
	outboxTrial *trial,
	mainTrial *trial,
	primaryFeed, peerRefFeed *sseFeed,
	anchor string,
	sseIDs *[]string,
	proof *apiFailoverProof,
	load *apiFailoverLoadState,
) error {
	if err := poll(ctx, 15*time.Second, func() (bool, error) {
		return load.primaryHandled.Load() > 0 && load.crossIdempotent.Load() > 0, nil
	}); err != nil {
		return fmt.Errorf("primary load warmup: %w", err)
	}
	ssePath := "/v1/sessions/" + sseSess.ExternalID
	rec2, err := b.submit(ctx, ssePath, sseTrial.Inputs[1])
	if err != nil {
		return err
	}
	*sseIDs = append(*sseIDs, rec2)
	if _, err = primaryFeed.untilType(ctx, "session.status_running", 10*time.Second); err != nil {
		return fmt.Errorf("primary SSE before crash: %w", err)
	}
	if _, err = sseTrial.wait(ctx, "partial", 15*time.Second); err != nil {
		return err
	}
	outboxRec, err := b.submit(ctx, "/v1/sessions/"+outboxSess.ExternalID, outboxTrial.Inputs[0])
	if err != nil {
		return err
	}
	f01, err := outboxTrial.wait(ctx, "F01", 15*time.Second)
	if err != nil || f01.PID != proof.PrimaryPID {
		return errors.Join(err, fmt.Errorf("expected primary F01 pid=%d, got %d", proof.PrimaryPID, f01.PID))
	}
	proc := b.children[proof.PrimaryPID]
	if proc == nil || proc.name != "server" {
		return errors.New("missing primary server process")
	}
	if err = proc.stop(); err != nil {
		return err
	}
	delete(b.children, proof.PrimaryPID)
	proof.PrimaryExited = true
	proof.Down = time.Now()
	b.sim.log.add("faults", mainTrial.ID, fmt.Sprintf("server sigkill pid=%d", proof.PrimaryPID))
	outboxTrial.release()
	sseTrial.release()
	switchTimer := time.AfterFunc(2*time.Second, func() { load.usePeer.Store(true) })
	defer switchTimer.Stop()
	if err = primaryFeed.drainUntilDisconnect(ctx, 10*time.Second); err != nil {
		return err
	}
	proof.SSEDisconnected = true
	proof.SSEBefore = len(primaryFeed.events)
	cursor := anchor
	if len(primaryFeed.events) > 0 {
		cursor = primaryFeed.events[len(primaryFeed.events)-1].ID
	}
	resumedFeed, err := peerBench.openFeed(ctx, ssePath, cursor)
	if err != nil {
		return err
	}
	takeoverEvent, err := awaitPeerOutbox(ctx, outboxTrial, proof.PeerPID)
	if err != nil {
		return err
	}
	if err = peerBench.verify(ctx, outboxTrial, outboxSess, []string{outboxRec}); err != nil {
		return fmt.Errorf("outbox peer verify: %w", err)
	}
	proof.OutboxPublisherPID = takeoverEvent.PID
	proof.OutboxTakenOver = true
	proof.OutboxTakeoverMS = time.Since(proof.Down).Milliseconds()
	if _, err = resumedFeed.untilIdle(ctx, 20*time.Second); err != nil {
		return fmt.Errorf("resumed SSE turn 2: %w", err)
	}
	if _, err = peerRefFeed.untilIdle(ctx, 20*time.Second); err != nil {
		return fmt.Errorf("peer ref SSE turn 2: %w", err)
	}
	if err = peerBench.canary(ctx, mainTrial, 0); err != nil {
		return fmt.Errorf("during-outage canary: %w", err)
	}
	proof.DuringCanaryMS = mainTrial.canaries[0]
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(time.Until(proof.Down.Add(10 * time.Second))):
	}
	if err = b.start(ctx, "server"); err != nil {
		return err
	}
	proof.Restarted = time.Now()
	proof.RestartedPID = b.findProcessPID("server")
	b.sim.log.add("faults", mainTrial.ID, fmt.Sprintf("server restarted pid=%d", proof.RestartedPID))
	rec3, err := b.submit(ctx, ssePath, sseTrial.Inputs[2])
	if err != nil {
		return err
	}
	*sseIDs = append(*sseIDs, rec3)
	if _, err = resumedFeed.untilIdle(ctx, 20*time.Second); err != nil {
		return fmt.Errorf("resumed SSE turn 3: %w", err)
	}
	if _, err = peerRefFeed.untilIdle(ctx, 20*time.Second); err != nil {
		return fmt.Errorf("peer ref SSE turn 3: %w", err)
	}
	if err = matchSSE(append(append([]event{}, primaryFeed.events...), resumedFeed.events...), peerRefFeed.events); err != nil {
		return err
	}
	proof.SSEAfter = len(resumedFeed.events)
	proof.SSETotal = len(peerRefFeed.events)
	if err = b.verify(ctx, sseTrial, sseSess, *sseIDs); err != nil {
		return fmt.Errorf("sse multi-turn verify: %w", err)
	}
	if err = b.canary(ctx, mainTrial, 1); err != nil {
		return fmt.Errorf("after-restart canary: %w", err)
	}
	proof.AfterCanaryMS = mainTrial.canaries[1]
	return nil
}

func (s *suite) checkAPIFailover() error {
	if len(s.Tasks) != 1 || len(s.Results) != 1 {
		return errors.New("incomplete api-failover suite")
	}
	r := s.Results[0]
	if r.Fault != apiFailoverProfile || !r.APIFailover.valid() || len(r.CanaryMS) != 2 {
		return errors.New("missing api-failover proof")
	}
	return nil
}

func (s *suite) apiFailoverReport() string {
	if s.Profile != apiFailoverProfile || len(s.Results) == 0 || s.Results[0].APIFailover == nil {
		return ""
	}
	p := s.Results[0].APIFailover
	return fmt.Sprintf("\n### API server failover\n\n- Primary pid=%d (exited=%t) → Peer pid=%d → Restarted pid=%d\n- Outbox takeover: publisher=%d (%t) in %d ms\n- SSE continuity: disconnected=%t, before=%d, after=%d, total=%d\n- Concurrent %d RPS load: %d/%d verified (%d missed) · primary_ok=%d primary_err=%d peer_ok=%d cross_idempotent=%d\n",
		p.PrimaryPID, p.PrimaryExited, p.PeerPID, p.RestartedPID,
		p.OutboxPublisherPID, p.OutboxTakenOver, p.OutboxTakeoverMS,
		p.SSEDisconnected, p.SSEBefore, p.SSEAfter, p.SSETotal,
		p.LoadRate, p.LoadVerified, p.LoadTotal, p.LoadMissed, p.PrimaryHandled, p.PrimaryErrors, p.PeerHandled, p.CrossInstanceIdempotent)
}
