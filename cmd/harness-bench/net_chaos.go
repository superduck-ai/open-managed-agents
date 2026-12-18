package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"golang.org/x/sync/errgroup"
)

const (
	netChaosProfile       = "net-chaos"
	netChaosHalfOpenFault = "net-chaos-half-open"
	netChaosLoadSeconds   = 45
	netChaosMultiTurns    = 6
	netChaosFlapCycles    = 4
)

var netChaosServices = []string{"postgres", "redis", "nats1", "nats2", "nats3"}

type chaosPolicy struct {
	release      chan struct{}
	jitterMinMS  int
	jitterMaxMS  int
	dropPermille int
	halfOpen     bool
	mu           sync.Mutex
	rng          *rand.Rand
	jittered     atomic.Int64
	dropped      atomic.Int64
	halfOpened   atomic.Int64
}

func newChaosPolicy(rng *rand.Rand, jitterMinMS, jitterMaxMS, dropPermille int, halfOpen bool) *chaosPolicy {
	return &chaosPolicy{
		release:      make(chan struct{}),
		jitterMinMS:  jitterMinMS,
		jitterMaxMS:  jitterMaxMS,
		dropPermille: dropPermille,
		halfOpen:     halfOpen,
		rng:          rng,
	}
}

func (c *chaosPolicy) roll(n int) int {
	if c == nil || c.rng == nil || n <= 0 {
		return 0
	}
	c.mu.Lock()
	v := c.rng.IntN(n)
	c.mu.Unlock()
	return v
}

func (p *partitionLink) setChaos(pol *chaosPolicy) {
	if p == nil {
		return
	}
	if prev := p.chaos.Swap(pol); prev != nil {
		close(prev.release)
	}
}

func (p *partitionLink) clearChaos() {
	p.setChaos(nil)
}

type chaosWriter struct {
	dst   io.Writer
	link  *partitionLink
	conn  net.Conn
	peer  net.Conn
	reply bool
	done  <-chan struct{}
}

func (w chaosWriter) closeSockets() {
	if w.conn != nil {
		_ = w.conn.Close()
	}
	if w.peer != nil {
		_ = w.peer.Close()
	}
}

func (w chaosWriter) Write(data []byte) (int, error) {
	pol := w.link.chaos.Load()
	if pol == nil {
		return w.dst.Write(data)
	}
	if pol.halfOpen && w.reply {
		pol.halfOpened.Add(1)
		select {
		case <-w.done:
			return 0, net.ErrClosed
		case <-pol.release:
			w.closeSockets()
			return 0, net.ErrClosed
		}
	}
	if pol.dropPermille > 0 && pol.roll(1000) < pol.dropPermille {
		pol.dropped.Add(1)
		w.closeSockets()
		return 0, net.ErrClosed
	}
	if pol.jitterMaxMS > 0 {
		span := max(1, pol.jitterMaxMS-pol.jitterMinMS+1)
		delayMS := pol.jitterMinMS + pol.roll(span)
		timer := time.NewTimer(time.Duration(delayMS) * time.Millisecond)
		select {
		case <-w.done:
			timer.Stop()
			return 0, net.ErrClosed
		case <-pol.release:
			timer.Stop()
		case <-timer.C:
		}
		pol.jittered.Add(1)
	}
	return w.dst.Write(data)
}

type netChaosProof struct {
	JitteredWrites    int64
	DroppedConns      int64
	HalfOpenWrites    int64
	HalfOpenCompleted bool
	FlapCycles        int
	FlapDisconnected  int
	FlapRefused       int
	RetriedRequests   int
	WorkersIntact     bool
	DuringCanaryMS    int64
	AfterCanaryMS     int64
	MultiTurnVerified int
	LoadRate          int
	LoadTotal         int
	LoadVerified      int
	LoadMissed        int
}

func (p *netChaosProof) valid() bool {
	if p == nil || p.JitteredWrites <= 0 || p.DroppedConns <= 0 || p.HalfOpenWrites <= 0 || !p.HalfOpenCompleted {
		return false
	}
	if p.FlapCycles != netChaosFlapCycles || p.FlapDisconnected <= 0 || p.FlapRefused <= 0 || p.RetriedRequests <= 0 {
		return false
	}
	if !p.WorkersIntact || p.DuringCanaryMS <= 0 || p.AfterCanaryMS <= 0 || p.MultiTurnVerified != netChaosMultiTurns {
		return false
	}
	return p.LoadRate > 0 && p.LoadTotal == p.LoadRate*netChaosLoadSeconds && p.LoadVerified == p.LoadTotal && p.LoadMissed == 0
}

type netChaosLoadState struct {
	loadWG        sync.WaitGroup
	multiWG       sync.WaitGroup
	retried       atomic.Int32
	verified      atomic.Int32
	missed        atomic.Int32
	multiVerified atomic.Int32
	errMu         sync.Mutex
	err           error
}

func (n *netChaosLoadState) recordErr(err error) {
	if err == nil {
		return
	}
	n.errMu.Lock()
	n.err = errors.Join(n.err, err)
	n.errMu.Unlock()
}

func (b *bench) submitRetrying(ctx context.Context, path, input string, retried *atomic.Int32) (string, error) {
	deadline := time.Now().Add(45 * time.Second)
	var lastErr error
	for attempt := 0; ; attempt++ {
		receipt, err := b.submit(ctx, path, input)
		if err == nil {
			return receipt, nil
		}
		lastErr = err
		if attempt == 0 && retried != nil {
			retried.Add(1)
		}
		if ctx.Err() != nil || time.Now().After(deadline) {
			return "", fmt.Errorf("submit after %d retries: %w", attempt+1, lastErr)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func isIntegrityVerifyErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "unexpected final state") || strings.Contains(msg, "history ") || strings.Contains(msg, "thread history diverged")
}

func (b *bench) verifyRetrying(ctx context.Context, tr *trial, sess db.Session, ids []string) error {
	deadline := time.Now().Add(45 * time.Second)
	for {
		err := b.verify(ctx, tr, sess, ids)
		if err == nil {
			return nil
		}
		if isIntegrityVerifyErr(err) || ctx.Err() != nil || time.Now().After(deadline) {
			return err
		}
		if err = sleepContext(ctx, 250*time.Millisecond); err != nil {
			return err
		}
	}
}

func (b *bench) prepareChaosSessions(ctx context.Context, loadTotal int, pID string) ([]db.Session, []db.Session, db.Session, *trial, error) {
	loadSessions := make([]db.Session, loadTotal)
	multiSessions := make([]db.Session, netChaosMultiTurns)
	var setup errgroup.Group
	setup.SetLimit(8)
	for i := range loadSessions {
		setup.Go(func() error {
			sess, err := b.session(ctx, b.agent, "")
			loadSessions[i] = sess
			return err
		})
	}
	for i := range multiSessions {
		setup.Go(func() error {
			sess, err := b.session(ctx, b.agent, "")
			multiSessions[i] = sess
			return err
		})
	}
	if err := setup.Wait(); err != nil {
		return nil, nil, db.Session{}, nil, err
	}
	halfOpenSess, err := b.session(ctx, b.agent, "")
	if err != nil {
		return nil, nil, db.Session{}, nil, err
	}
	halfID := fmt.Sprintf("e%s%012x", pID[:min(2, len(pID))], time.Now().UnixNano()&0xffffffffffff)
	halfTrial := newTrial(task(halfID, netChaosHalfOpenFault, 1))
	b.sim.active.Store(halfOpenSess.UUID, halfTrial)
	b.sim.active.Store(halfID, halfTrial)
	return loadSessions, multiSessions, halfOpenSess, halfTrial, nil
}

func (b *bench) startNetChaosLoad(ctx context.Context, state *netChaosLoadState, loadSessions, multiSessions []db.Session, rate int, prefix string) {
	interval := time.Second / time.Duration(rate)
	start := time.Now()
	state.loadWG.Go(func() {
		var reqWG sync.WaitGroup
		for i, sess := range loadSessions {
			due := start.Add(time.Duration(i) * interval)
			select {
			case <-ctx.Done():
			case <-time.After(time.Until(due)):
			}
			if ctx.Err() != nil {
				break
			}
			reqWG.Go(func() {
				b.runChaosLoadItem(ctx, state, sess, fmt.Sprintf("a%s%04x", prefix, i))
			})
		}
		reqWG.Wait()
	})
	for i, sess := range multiSessions {
		state.multiWG.Go(func() {
			b.runChaosMultiItem(ctx, state, sess, fmt.Sprintf("b%s%02x%08x", prefix, i, time.Now().UnixNano()&0xffffffff))
		})
	}
}

func (b *bench) runChaosLoadItem(ctx context.Context, state *netChaosLoadState, sess db.Session, id string) {
	b.runChaosLoadItemWithFault(ctx, state, sess, id, "baseline")
}

func (b *bench) runChaosLoadItemWithFault(ctx context.Context, state *netChaosLoadState, sess db.Session, id, fault string) {
	tr := newTrial(task(id, fault, 1))
	tr.release()
	b.sim.active.Store(sess.UUID, tr)
	b.sim.active.Store(id, tr)
	defer b.sim.active.Delete(sess.UUID)
	defer b.sim.active.Delete(id)
	path := "/v1/sessions/" + sess.ExternalID
	receipt, err := b.submitRetrying(ctx, path, tr.Inputs[0], &state.retried)
	if err != nil {
		state.missed.Add(1)
		state.recordErr(err)
		return
	}
	again, err := b.submitRetrying(ctx, path, tr.Inputs[0], &state.retried)
	if err != nil || again != receipt {
		state.missed.Add(1)
		state.recordErr(errors.Join(err, errors.New("chaos idempotent receipt mismatch")))
		return
	}
	if err = b.verifyRetrying(ctx, tr, sess, []string{receipt}); err != nil {
		state.missed.Add(1)
		state.recordErr(err)
		return
	}
	state.verified.Add(1)
}

func (b *bench) runChaosMultiItem(ctx context.Context, state *netChaosLoadState, sess db.Session, id string) {
	b.runChaosMultiItemWithFault(ctx, state, sess, id, "baseline", 3)
}

func (b *bench) runChaosMultiItemWithFault(ctx context.Context, state *netChaosLoadState, sess db.Session, id, fault string, totalTurns int) {
	tr := newTrial(task(id, fault, totalTurns))
	tr.release()
	b.sim.active.Store(sess.UUID, tr)
	b.sim.active.Store(id, tr)
	defer b.sim.active.Delete(sess.UUID)
	defer b.sim.active.Delete(id)
	path := "/v1/sessions/" + sess.ExternalID
	var ids []string
	for turn := range totalTurns {
		rec, err := b.submitRetrying(ctx, path, tr.Inputs[turn], &state.retried)
		if err != nil {
			state.recordErr(fmt.Errorf("chaos multi-turn %d: %w", turn+1, err))
			return
		}
		ids = append(ids, rec)
		step := newTrial(plan{ID: id, Fault: fault, Turns: turn + 1, Inputs: tr.Inputs[:turn+1], Expected: tr.Expected[:turn+1]})
		step.release()
		if err = b.verifyRetrying(ctx, step, sess, ids); err != nil {
			state.recordErr(fmt.Errorf("chaos multi-turn verify %d: %w", turn+1, err))
			return
		}
	}
	state.multiVerified.Add(1)
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (b *bench) runNetChaosPhase1(ctx context.Context, rng *rand.Rand, proof *netChaosProof, pID string) error {
	policies := make(map[string]*chaosPolicy, len(netChaosServices))
	for _, name := range netChaosServices {
		link := b.services[name]
		if link == nil {
			return fmt.Errorf("missing proxy link %s", name)
		}
		pol := newChaosPolicy(rng, 15, 85, 12, false)
		policies[name] = pol
		link.setChaos(pol)
	}
	b.sim.log.add("faults", pID, "phase1 jitter=15..85ms drop=1.2%")
	defer func() {
		for _, name := range netChaosServices {
			b.services[name].clearChaos()
		}
	}()
	if err := sleepContext(ctx, 10*time.Second); err != nil {
		return err
	}
	for _, name := range netChaosServices {
		b.services[name].clearChaos()
		proof.JitteredWrites += policies[name].jittered.Load()
		proof.DroppedConns += policies[name].dropped.Load()
	}
	return nil
}

func (b *bench) runNetChaosPhase2(ctx context.Context, rng *rand.Rand, halfOpenSess db.Session, halfTrial *trial, proof *netChaosProof, pID string) error {
	halfRec, err := b.submitRetrying(ctx, "/v1/sessions/"+halfOpenSess.ExternalID, halfTrial.Inputs[0], nil)
	if err != nil {
		return err
	}
	if _, err = halfTrial.wait(ctx, "partial", 20*time.Second); err != nil {
		return fmt.Errorf("half-open partial: %w", err)
	}
	policies := make(map[string]*chaosPolicy, len(netChaosServices))
	for _, name := range netChaosServices {
		pol := newChaosPolicy(rng, 0, 0, 0, true)
		policies[name] = pol
		b.services[name].setChaos(pol)
	}
	b.sim.log.add("faults", pID, "phase2 half-open stalled on pg/redis/nats")
	defer func() {
		for _, name := range netChaosServices {
			b.services[name].clearChaos()
		}
		halfTrial.release()
	}()
	if err = sleepContext(ctx, 2500*time.Millisecond); err != nil {
		return err
	}
	b.services["postgres"].clearChaos()
	if err = sleepContext(ctx, 1500*time.Millisecond); err != nil {
		return err
	}
	for _, name := range netChaosServices {
		b.services[name].clearChaos()
		proof.HalfOpenWrites += policies[name].halfOpened.Load()
	}
	halfTrial.release()
	if err = b.verifyRetrying(ctx, halfTrial, halfOpenSess, []string{halfRec}); err != nil {
		return fmt.Errorf("half-open verify: %w", err)
	}
	proof.HalfOpenCompleted = true
	return nil
}

type flapStep struct {
	services []string
	downFor  time.Duration
	canary   bool
}

func (b *bench) runNetChaosPhase3(ctx context.Context, mainTrial *trial, proof *netChaosProof, pID string) error {
	steps := []flapStep{
		{services: []string{"postgres"}, downFor: 1500 * time.Millisecond},
		{services: []string{"nats1", "nats2"}, downFor: 2000 * time.Millisecond, canary: true},
		{services: []string{"redis"}, downFor: 2000 * time.Millisecond},
		{services: []string{"postgres", "nats3"}, downFor: 1500 * time.Millisecond},
	}
	defer func() {
		for _, name := range netChaosServices {
			b.services[name].heal()
		}
	}()
	for idx, step := range steps {
		for _, name := range step.services {
			proof.FlapDisconnected += b.services[name].cut()
		}
		b.sim.log.add("faults", pID, fmt.Sprintf("phase3 flap cycle=%d cut=%v", idx+1, step.services))
		if err := sleepContext(ctx, step.downFor); err != nil {
			return err
		}
		for _, name := range step.services {
			proof.FlapRefused += b.services[name].denied()
			b.services[name].heal()
		}
		proof.FlapCycles++
		if step.canary {
			if err := b.canary(ctx, mainTrial, 0); err != nil {
				return fmt.Errorf("during-flap canary: %w", err)
			}
			proof.DuringCanaryMS = mainTrial.canaries[0]
		}
		if err := sleepContext(ctx, 1500*time.Millisecond); err != nil {
			return err
		}
	}
	return nil
}

func (b *bench) runNetChaos(ctx context.Context, s *suite) error {
	beforePIDs := b.survivorWorkerPIDs()
	if len(beforePIDs) != 3 {
		return fmt.Errorf("expected 3 harness workers, got %d", len(beforePIDs))
	}
	p := s.Tasks[0]
	proof := &netChaosProof{
		LoadRate:  s.Rate,
		LoadTotal: s.Rate * netChaosLoadSeconds,
	}
	loadSessions, multiSessions, halfOpenSess, halfTrial, err := b.prepareChaosSessions(ctx, proof.LoadTotal, p.ID)
	if err != nil {
		return err
	}
	defer func() {
		halfTrial.release()
		b.sim.active.Delete(halfOpenSess.UUID)
		b.sim.active.Delete(halfTrial.ID)
	}()
	state := &netChaosLoadState{}
	b.startNetChaosLoad(ctx, state, loadSessions, multiSessions, s.Rate, p.ID)
	rng := rand.New(rand.NewPCG(s.Seed, 369))
	mainTrial := newTrial(p)
	phaseErr := sleepContext(ctx, 2*time.Second)
	if phaseErr == nil {
		phaseErr = b.runNetChaosPhase1(ctx, rng, proof, p.ID)
	}
	if phaseErr == nil {
		phaseErr = b.runNetChaosPhase2(ctx, rng, halfOpenSess, halfTrial, proof, p.ID)
	}
	if phaseErr == nil {
		phaseErr = b.runNetChaosPhase3(ctx, mainTrial, proof, p.ID)
	}
	state.loadWG.Wait()
	state.multiWG.Wait()
	if phaseErr == nil {
		if err := b.canary(ctx, mainTrial, 1); err != nil {
			phaseErr = fmt.Errorf("after-chaos canary: %w", err)
		} else {
			proof.AfterCanaryMS = mainTrial.canaries[1]
		}
	}
	proof.WorkersIntact = b.workersReady(3) && slices.Equal(beforePIDs, b.survivorWorkerPIDs())
	drainErr := b.drain(ctx)
	sampleErr := b.sample(ctx, s, p.ID)
	proof.RetriedRequests = int(state.retried.Load())
	proof.MultiTurnVerified = int(state.multiVerified.Load())
	proof.LoadVerified = int(state.verified.Load())
	proof.LoadMissed = int(state.missed.Load())
	state.errMu.Lock()
	loadErr := state.err
	state.errMu.Unlock()
	runErr := errors.Join(phaseErr, loadErr, drainErr, sampleErr)
	r := outcome{
		ID:         p.ID,
		Fault:      netChaosProfile,
		NetChaos:   proof,
		CanaryMS:   mainTrial.canaries,
		Hit:        runErr == nil && proof.valid(),
		DurationMS: int64(proof.LoadTotal) * 1000 / int64(s.Rate),
	}
	if runErr != nil {
		r.Failure = runErr.Error()
	}
	s.Results = append(s.Results, r)
	return runErr
}

func (s *suite) checkNetChaos() error {
	if len(s.Tasks) != 1 || len(s.Results) != 1 {
		return errors.New("incomplete net-chaos suite")
	}
	r := s.Results[0]
	if r.Fault != netChaosProfile || !r.NetChaos.valid() || len(r.CanaryMS) != 2 {
		return errors.New("missing net-chaos proof")
	}
	return nil
}

func (s *suite) netChaosReport() string {
	if s.Profile != netChaosProfile || len(s.Results) == 0 || s.Results[0].NetChaos == nil {
		return ""
	}
	p := s.Results[0].NetChaos
	return fmt.Sprintf("\n### Network chaos & intermittent failures\n\n- Jitter & drop: jittered_writes=%d dropped_conns=%d\n- Half-open stalls: stalled_writes=%d completed=%t\n- Flapping (%d cycles): disconnected=%d refused=%d · Workers intact=%t · Canary=[%d %d] ms\n- Concurrent %d RPS load: %d/%d verified (%d missed, retried=%d) · Multi-turn (3 turns): %d/%d\n",
		p.JitteredWrites, p.DroppedConns,
		p.HalfOpenWrites, p.HalfOpenCompleted,
		p.FlapCycles, p.FlapDisconnected, p.FlapRefused, p.WorkersIntact, p.DuringCanaryMS, p.AfterCanaryMS,
		p.LoadRate, p.LoadVerified, p.LoadTotal, p.LoadMissed, p.RetriedRequests, p.MultiTurnVerified, netChaosMultiTurns)
}
