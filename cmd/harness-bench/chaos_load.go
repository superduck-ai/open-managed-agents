package main

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"golang.org/x/sync/errgroup"
)

const (
	chaosLoadProfile         = "chaos-load"
	chaosLoadItemFault       = "chaos-load-item"
	chaosLoadDurationSeconds = 60
	chaosLoadMultiSessions   = 8
	chaosLoadMultiTurns      = 4
	chaosLoadWaves           = 6
	chaosFaultWorkerKill     = "worker-sigkill"
	chaosFaultWorkerTerm     = "worker-sigterm"
	chaosFaultNATSKill       = "nats-leader-kill"
	chaosFaultRedisCut       = "redis-outage"
	chaosFaultNetJitter      = "pg-net-jitter"
	chaosFaultProviderBurst  = "provider-429-burst"
)

var chaosFaultPool = []string{
	chaosFaultWorkerKill,
	chaosFaultWorkerTerm,
	chaosFaultNATSKill,
	chaosFaultRedisCut,
	chaosFaultNetJitter,
	chaosFaultProviderBurst,
}

type chaosWave struct {
	Index   int
	Faults  [2]string
	Workers [2]string
}

func buildChaosWaves(seed uint64) []chaosWave {
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	p1 := slices.Clone(chaosFaultPool)
	p2 := slices.Clone(chaosFaultPool)
	rng.Shuffle(len(p1), func(i, j int) { p1[i], p1[j] = p1[j], p1[i] })
	rng.Shuffle(len(p2), func(i, j int) { p2[i], p2[j] = p2[j], p2[i] })
	for i := range p1 {
		if p1[i] == p2[i] {
			j := (i + 1) % len(p2)
			p2[i], p2[j] = p2[j], p2[i]
		}
	}
	waves := make([]chaosWave, chaosLoadWaves)
	workers := []string{"w1", "w2", "w3"}
	for i := range chaosLoadWaves {
		w := slices.Clone(workers)
		rng.Shuffle(len(w), func(a, b int) { w[a], w[b] = w[b], w[a] })
		waves[i] = chaosWave{
			Index:   i + 1,
			Faults:  [2]string{p1[i], p2[i]},
			Workers: [2]string{w[0], w[1]},
		}
	}
	return waves
}

type chaosLoadProof struct {
	Seed              uint64
	Rate              int
	WavesPlanned      int
	WavesCompleted    int
	FaultsInjected    int
	WaveLog           []string
	WorkerKills       int
	WorkerTerms       int
	NATSLeaderKills   int
	RedisOutages      int
	NetJitterWindows  int
	ProviderBursts    int
	ProviderFaultsHit int64
	ProxyJittered     int64
	ProxyDropped      int64
	ProxyRefused      int64
	LoadTotal         int
	LoadVerified      int
	LoadMissed        int
	LoadRetried       int64
	MultiTotal        int
	MultiVerified     int
	DuringCanaryMS    int64
	AfterCanaryMS     int64
}

func (p *chaosLoadProof) validCounts() bool {
	if p.WavesPlanned != chaosLoadWaves || p.WavesCompleted != chaosLoadWaves || p.FaultsInjected != chaosLoadWaves*2 || len(p.WaveLog) != chaosLoadWaves {
		return false
	}
	if p.WorkerKills != 2 || p.WorkerTerms != 2 || p.NATSLeaderKills != 2 || p.RedisOutages != 2 || p.NetJitterWindows != 2 || p.ProviderBursts != 2 {
		return false
	}
	return p.ProviderFaultsHit > 0 && p.ProxyJittered > 0 && p.ProxyRefused > 0
}

func (p *chaosLoadProof) valid() bool {
	if p == nil || !p.validCounts() {
		return false
	}
	if p.LoadTotal <= 0 || p.LoadVerified != p.LoadTotal || p.LoadMissed != 0 {
		return false
	}
	if p.MultiTotal != chaosLoadMultiSessions || p.MultiVerified != chaosLoadMultiSessions {
		return false
	}
	return p.DuringCanaryMS > 0 && p.AfterCanaryMS > 0
}

func shouldInjectBurstHash(id string) bool {
	h := fnv.New32a()
	_, _ = h.Write([]byte(id))
	return h.Sum32()%3 == 0
}

func (s *simulator) maybeInjectChaosBurst(w http.ResponseWriter, t *trial) bool {
	if !s.chaosBurst.Load() || t.attempts.Add(1) != 1 || !shouldInjectBurstHash(t.ID) {
		return false
	}
	hit := s.chaosBurstHits.Add(1)
	w.Header().Set("Content-Type", "application/json")
	if hit%2 == 1 {
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"chaos burst 429"}}`))
	} else {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"api_error","message":"chaos burst 500"}}`))
	}
	return true
}

func (b *bench) takeWorkerProcess(mu *sync.Mutex, name string) (int, *process, error) {
	mu.Lock()
	defer mu.Unlock()
	for pid, proc := range b.children {
		if proc != nil && proc.name == name {
			delete(b.children, pid)
			return pid, proc, nil
		}
	}
	return 0, nil, fmt.Errorf("missing worker process %s", name)
}

func (b *bench) startWorkerGuarded(ctx context.Context, mu *sync.Mutex, name string) error {
	mu.Lock()
	defer mu.Unlock()
	return b.start(ctx, name)
}

func (b *bench) chaosWorkerKill(ctx context.Context, workerMu, proofMu *sync.Mutex, proof *chaosLoadProof, workerName, pID string) error {
	pid, proc, err := b.takeWorkerProcess(workerMu, workerName)
	if err != nil {
		return err
	}
	if err = proc.stop(); err != nil {
		return err
	}
	b.sim.log.add("faults", pID, fmt.Sprintf("chaos-wave %s sigkill pid=%d", workerName, pid))
	if err = sleepContext(ctx, 4*time.Second); err != nil {
		return err
	}
	proofMu.Lock()
	proof.WorkerKills++
	proofMu.Unlock()
	return nil
}

func (b *bench) chaosWorkerTerm(ctx context.Context, workerMu, proofMu *sync.Mutex, proof *chaosLoadProof, workerName, pID string) error {
	pid, proc, err := b.takeWorkerProcess(workerMu, workerName)
	if err != nil {
		return err
	}
	if err = proc.cmd.Process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	select {
	case <-proc.done:
	case <-time.After(15 * time.Second):
		if err = proc.stop(); err != nil {
			return err
		}
	}
	b.sim.log.add("faults", pID, fmt.Sprintf("chaos-wave %s sigterm pid=%d", workerName, pid))
	if err = sleepContext(ctx, 2*time.Second); err != nil {
		return err
	}
	proofMu.Lock()
	proof.WorkerTerms++
	proofMu.Unlock()
	return nil
}

func (b *bench) chaosNATSKill(ctx context.Context, natsMu, proofMu *sync.Mutex, proof *chaosLoadProof, pID string) error {
	natsMu.Lock()
	defer natsMu.Unlock()
	info, err := b.stream.Info(ctx)
	if err != nil || info.Cluster == nil || info.Cluster.Leader == "" {
		return errors.Join(err, errors.New("chaos nats leader lookup failed"))
	}
	leader := info.Cluster.Leader
	if _, err = b.compose(ctx, "kill", "-s", "SIGKILL", leader); err != nil {
		return err
	}
	b.services[leader].cut()
	b.sim.log.add("faults", pID, "chaos-wave nats kill "+leader)
	if err = poll(ctx, 25*time.Second, func() (bool, error) {
		q, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		defer cancel()
		next, e := b.stream.Info(q)
		return e == nil && next.Cluster != nil && next.Cluster.Leader != "" && next.Cluster.Leader != leader, nil
	}); err != nil {
		b.services[leader].heal()
		_ = b.startService(ctx, leader, "4222")
		return fmt.Errorf("nats re-election after killing %s: %w", leader, err)
	}
	if err = sleepContext(ctx, 3*time.Second); err != nil {
		b.services[leader].heal()
		_ = b.startService(ctx, leader, "4222")
		return err
	}
	refused := int64(b.services[leader].denied())
	b.services[leader].heal()
	if err = b.startService(ctx, leader, "4222"); err != nil {
		return err
	}
	if err = poll(ctx, 40*time.Second, func() (bool, error) {
		q, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		defer cancel()
		next, e := b.stream.Info(q)
		if e != nil || next.Cluster == nil || next.Cluster.Leader == "" || len(next.Cluster.Replicas) != 2 {
			return false, nil
		}
		online := next.Cluster.Leader == leader
		for _, rep := range next.Cluster.Replicas {
			if !rep.Current || rep.Offline {
				return false, nil
			}
			online = online || rep.Name == leader
		}
		return online, nil
	}); err != nil {
		return fmt.Errorf("nats replica %s sync: %w", leader, err)
	}
	proofMu.Lock()
	proof.ProxyRefused += refused
	proof.NATSLeaderKills++
	proofMu.Unlock()
	return nil
}

func (b *bench) chaosRedisCut(ctx context.Context, proofMu *sync.Mutex, proof *chaosLoadProof, pID string) error {
	link := b.services["redis"]
	if link == nil {
		return errors.New("missing redis proxy link")
	}
	link.cut()
	b.sim.log.add("faults", pID, "chaos-wave redis cut 4s")
	err := sleepContext(ctx, 4*time.Second)
	refused := int64(link.denied())
	link.heal()
	if err != nil {
		return err
	}
	proofMu.Lock()
	proof.ProxyRefused += refused
	proof.RedisOutages++
	proofMu.Unlock()
	return nil
}

func (b *bench) chaosNetJitter(ctx context.Context, rng *rand.Rand, proofMu *sync.Mutex, proof *chaosLoadProof, pID string) error {
	services := []string{"postgres", "nats1", "nats2", "nats3"}
	policies := make(map[string]*chaosPolicy, len(services))
	for _, name := range services {
		link := b.services[name]
		if link == nil {
			return fmt.Errorf("missing proxy link %s", name)
		}
		pol := newChaosPolicy(rng, 15, 65, 15, false)
		policies[name] = pol
		link.setChaos(pol)
	}
	b.sim.log.add("faults", pID, "chaos-wave pg+nats jitter=15..65ms drop=1.5% 5s")
	err := sleepContext(ctx, 5*time.Second)
	var jittered, dropped int64
	for _, name := range services {
		b.services[name].clearChaos()
		jittered += policies[name].jittered.Load()
		dropped += policies[name].dropped.Load()
	}
	if err != nil {
		return err
	}
	proofMu.Lock()
	proof.ProxyJittered += jittered
	proof.ProxyDropped += dropped
	proof.NetJitterWindows++
	proofMu.Unlock()
	return nil
}

func (b *bench) chaosProviderBurst(ctx context.Context, proofMu *sync.Mutex, proof *chaosLoadProof, pID string) error {
	b.sim.chaosBurst.Store(true)
	b.sim.log.add("faults", pID, "chaos-wave provider-429-500-burst 5s")
	err := sleepContext(ctx, 5*time.Second)
	b.sim.chaosBurst.Store(false)
	if err != nil {
		return err
	}
	proofMu.Lock()
	proof.ProviderBursts++
	proofMu.Unlock()
	return nil
}

func (b *bench) runChaosPrimitive(ctx context.Context, rng *rand.Rand, fault, worker string, workerMu, natsMu, proofMu *sync.Mutex, proof *chaosLoadProof, pID string) error {
	switch fault {
	case chaosFaultWorkerKill:
		return b.chaosWorkerKill(ctx, workerMu, proofMu, proof, worker, pID)
	case chaosFaultWorkerTerm:
		return b.chaosWorkerTerm(ctx, workerMu, proofMu, proof, worker, pID)
	case chaosFaultNATSKill:
		return b.chaosNATSKill(ctx, natsMu, proofMu, proof, pID)
	case chaosFaultRedisCut:
		return b.chaosRedisCut(ctx, proofMu, proof, pID)
	case chaosFaultNetJitter:
		return b.chaosNetJitter(ctx, rng, proofMu, proof, pID)
	case chaosFaultProviderBurst:
		return b.chaosProviderBurst(ctx, proofMu, proof, pID)
	default:
		return fmt.Errorf("unknown chaos fault %s", fault)
	}
}

func (b *bench) executeChaosWave(ctx context.Context, rng *rand.Rand, wave chaosWave, workerMu, natsMu, proofMu *sync.Mutex, proof *chaosLoadProof, mainTrial *trial) error {
	var wg errgroup.Group
	var restart []string
	for idx := range 2 {
		fault := wave.Faults[idx]
		worker := wave.Workers[idx]
		if fault == chaosFaultWorkerKill || fault == chaosFaultWorkerTerm {
			restart = append(restart, worker)
		}
		wg.Go(func() error {
			return b.runChaosPrimitive(ctx, rng, fault, worker, workerMu, natsMu, proofMu, proof, mainTrial.ID)
		})
	}
	waveErr := wg.Wait()
	for _, worker := range restart {
		if err := b.startWorkerGuarded(ctx, workerMu, worker); err != nil {
			waveErr = errors.Join(waveErr, err)
		}
	}
	if waveErr != nil {
		return fmt.Errorf("wave %d (%s + %s): %w", wave.Index, wave.Faults[0], wave.Faults[1], waveErr)
	}
	if len(restart) > 0 {
		if err := b.membership(ctx, 3); err != nil {
			return fmt.Errorf("wave %d worker membership: %w", wave.Index, err)
		}
	}
	proof.WavesCompleted++
	proof.FaultsInjected += 2
	proof.WaveLog = append(proof.WaveLog, fmt.Sprintf("W%d[%s+%s]", wave.Index, wave.Faults[0], wave.Faults[1]))
	if wave.Index == chaosLoadWaves/2 {
		if err := b.canary(ctx, mainTrial, 0); err != nil {
			return fmt.Errorf("mid-chaos canary: %w", err)
		}
		proof.DuringCanaryMS = mainTrial.canaries[0]
	}
	return sleepContext(ctx, 2*time.Second)
}

func (b *bench) startChaosLoadTraffic(ctx context.Context, state *netChaosLoadState, loadSessions, multiSessions []db.Session, rate int, prefix string) {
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
				b.runChaosLoadItemWithFault(ctx, state, sess, fmt.Sprintf("c%s%04x", prefix, i), chaosLoadItemFault)
			})
		}
		reqWG.Wait()
	})
	for i, sess := range multiSessions {
		state.multiWG.Go(func() {
			b.runChaosMultiItemWithFault(ctx, state, sess, fmt.Sprintf("b%s%02x%08x", prefix, i, time.Now().UnixNano()&0xffffffff), chaosLoadItemFault, chaosLoadMultiTurns)
		})
	}
}

func (b *bench) prepareChaosLoadSessions(ctx context.Context, loadTotal int) ([]db.Session, []db.Session, error) {
	loadSessions := make([]db.Session, loadTotal)
	multiSessions := make([]db.Session, chaosLoadMultiSessions)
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
		return nil, nil, err
	}
	return loadSessions, multiSessions, nil
}

func (b *bench) runChaosLoad(ctx context.Context, s *suite) error {
	p := s.Tasks[0]
	waves := buildChaosWaves(s.Seed)
	proof := &chaosLoadProof{
		Seed:         s.Seed,
		Rate:         s.Rate,
		WavesPlanned: len(waves),
		LoadTotal:    s.Rate * chaosLoadDurationSeconds,
		MultiTotal:   chaosLoadMultiSessions,
	}
	loadSessions, multiSessions, err := b.prepareChaosLoadSessions(ctx, proof.LoadTotal)
	if err != nil {
		return err
	}
	state := &netChaosLoadState{}
	b.startChaosLoadTraffic(ctx, state, loadSessions, multiSessions, s.Rate, p.ID[:min(6, len(p.ID))])

	rng := rand.New(rand.NewPCG(s.Seed, 374))
	mainTrial := newTrial(p)
	var workerMu, natsMu, proofMu sync.Mutex
	waveErr := sleepContext(ctx, 2*time.Second)
	for _, wave := range waves {
		if waveErr != nil {
			break
		}
		waveErr = b.executeChaosWave(ctx, rng, wave, &workerMu, &natsMu, &proofMu, proof, mainTrial)
	}
	state.loadWG.Wait()
	state.multiWG.Wait()
	if waveErr == nil {
		if err := b.canary(ctx, mainTrial, 1); err != nil {
			waveErr = fmt.Errorf("after-chaos canary: %w", err)
		} else {
			proof.AfterCanaryMS = mainTrial.canaries[1]
		}
	}
	drainErr := b.drain(ctx)
	sampleErr := b.sample(ctx, s, p.ID)
	proof.ProviderFaultsHit = b.sim.chaosBurstHits.Load()
	proof.LoadVerified = int(state.verified.Load())
	proof.LoadMissed = int(state.missed.Load())
	proof.LoadRetried = int64(state.retried.Load())
	proof.MultiVerified = int(state.multiVerified.Load())
	state.errMu.Lock()
	loadErr := state.err
	state.errMu.Unlock()
	combinedErr := errors.Join(waveErr, loadErr, drainErr, sampleErr)
	r := outcome{
		ID:         p.ID,
		Fault:      chaosLoadProfile,
		ChaosLoad:  proof,
		CanaryMS:   mainTrial.canaries,
		Hit:        combinedErr == nil && proof.valid(),
		DurationMS: int64(proof.LoadTotal) * 1000 / int64(s.Rate),
	}
	if combinedErr != nil {
		r.Failure = combinedErr.Error()
	}
	s.Results = append(s.Results, r)
	return combinedErr
}

func (s *suite) checkChaosLoad() error {
	if len(s.Tasks) != 1 || len(s.Results) != 1 {
		return errors.New("incomplete chaos-load suite")
	}
	r := s.Results[0]
	if r.Fault != chaosLoadProfile || !r.ChaosLoad.valid() || len(r.CanaryMS) != 2 {
		return errors.New("missing chaos-load proof")
	}
	return nil
}

func (s *suite) chaosLoadReport() string {
	if s.Profile != chaosLoadProfile || len(s.Results) == 0 || s.Results[0].ChaosLoad == nil {
		return ""
	}
	p := s.Results[0].ChaosLoad
	return fmt.Sprintf("\n### Combinatorial chaos under sustained %d RPS load (seed=%d)\n\n- Waves (%d/%d, faults=%d): %s\n- Breakdown: sigkill=%d sigterm=%d nats_kill=%d redis_cut=%d jitter_windows=%d provider_bursts=%d\n- Telemetry: provider_429_500=%d proxy_jittered=%d proxy_dropped=%d proxy_refused=%d\n- Load: %d/%d verified (%d missed, retried=%d) · Multi-turn (4 turns): %d/%d · Canary=[%d %d] ms\n",
		p.Rate, p.Seed, p.WavesCompleted, p.WavesPlanned, p.FaultsInjected, strings.Join(p.WaveLog, ", "),
		p.WorkerKills, p.WorkerTerms, p.NATSLeaderKills, p.RedisOutages, p.NetJitterWindows, p.ProviderBursts,
		p.ProviderFaultsHit, p.ProxyJittered, p.ProxyDropped, p.ProxyRefused,
		p.LoadVerified, p.LoadTotal, p.LoadMissed, p.LoadRetried, p.MultiVerified, p.MultiTotal, p.DuringCanaryMS, p.AfterCanaryMS)
}
