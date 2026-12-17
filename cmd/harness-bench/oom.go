package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence/tiered"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/harnessworker"
	"github.com/superduck-ai/open-managed-agents/internal/redisclient"
	"golang.org/x/sync/errgroup"
)

const (
	oomProfile             = "oom"
	oomVictimFault         = "oom-victim"
	oomSpikeFault          = "oom-spike"
	oomWorkerID            = "w4-oom"
	linuxWorkerBin         = "oma-harness-worker-linux"
	oomLoadSeconds         = 45
	oomPayloadBytes        = 16 * 1024
	oomContainerMemoryMB   = 96
	oomSurvivorMemoryLimit = "64MiB"
	oomMultiTurnCount      = 6
)

type oomProof struct {
	ContainerName          string
	ContainerMemoryLimitMB int
	SurvivorGOMEMLIMIT     string
	OOMKilled              bool
	OOMExitCode            int
	OOMAt                  time.Time
	VictimHandoffEpoch     int64
	VictimTakeoverPID      int
	VictimRecoveryMS       int64
	SpikeRecovered         bool
	SpikeHandoffEpoch      int64
	SurvivorsIntact        bool
	BeforeRSSKiB           int64
	PeakRSSKiB             int64
	AfterRSSKiB            int64
	PeakMemoryCacheBytes   int64
	PeakDiskCacheBytes     int64
	DuringCanaryMS         int64
	AfterCanaryMS          int64
	MultiTurnVerified      int
	PayloadBytes           int
	LoadRate               int
	LoadTotal              int
	LoadVerified           int
	LoadMissed             int
}

func (p *oomProof) valid() bool {
	if p == nil || p.ContainerName == "" || p.ContainerMemoryLimitMB != oomContainerMemoryMB || p.SurvivorGOMEMLIMIT != oomSurvivorMemoryLimit {
		return false
	}
	if !p.OOMKilled || p.OOMExitCode != 137 || p.OOMAt.IsZero() {
		return false
	}
	if p.VictimHandoffEpoch < 2 || p.VictimTakeoverPID <= 0 || p.VictimRecoveryMS <= 0 {
		return false
	}
	if !p.SpikeRecovered || p.SpikeHandoffEpoch < 2 || !p.SurvivorsIntact {
		return false
	}
	if p.BeforeRSSKiB <= 0 || p.PeakRSSKiB <= 0 || p.AfterRSSKiB <= 0 {
		return false
	}
	if p.PeakMemoryCacheBytes <= 0 || p.PeakMemoryCacheBytes > 3*tiered.DefaultMemoryMaxBytes || p.PeakDiskCacheBytes <= 0 {
		return false
	}
	if p.DuringCanaryMS <= 0 || p.AfterCanaryMS <= 0 || p.MultiTurnVerified != oomMultiTurnCount || p.PayloadBytes != oomPayloadBytes {
		return false
	}
	return p.LoadRate > 0 && p.LoadTotal == p.LoadRate*oomLoadSeconds && p.LoadVerified == p.LoadTotal && p.LoadMissed == 0
}

func largePayloadTask(id, fault string, turns, padBytes int) plan {
	p := plan{ID: id, Fault: fault, Turns: turns}
	pad := strings.Repeat("M", padBytes)
	markers := make([]string, 0, turns)
	for i := 1; i <= turns; i++ {
		markerText := fmt.Sprintf("BENCH-%s-%d", id, i)
		markers = append(markers, markerText)
		p.Inputs = append(p.Inputs, markerText+"\n"+pad)
		digest := sha256.Sum256([]byte(strings.Join(markers, "/")))
		p.Expected = append(p.Expected, fmt.Sprintf("OK-%x", digest[:8]))
	}
	return p
}

func (s *stack) buildLinuxWorker(ctx context.Context, overlay string) error {
	out, err := exec.CommandContext(ctx, "docker", "info", "--format", "{{.Architecture}}").Output()
	if err != nil {
		return fmt.Errorf("detect docker architecture: %w", err)
	}
	arch := strings.TrimSpace(string(out))
	switch arch {
	case "aarch64", "arm64":
		arch = "arm64"
	case "x86_64", "amd64":
		arch = "amd64"
	default:
		return fmt.Errorf("unsupported docker architecture %q", arch)
	}
	cmd := exec.CommandContext(ctx, "go", "build", "-overlay", overlay, "-o", filepath.Join(s.dir, linuxWorkerBin), "./cmd/oma-harness-worker")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH="+arch)
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func (b *bench) startOOMContainer(ctx context.Context) (string, error) {
	name := b.project + "-" + oomWorkerID
	cacheDir := filepath.Join(b.dir, oomWorkerID)
	if err := os.MkdirAll(cacheDir, 0700); err != nil {
		return "", err
	}
	args := []string{
		"run", "-d", "--name", name, "--network=host",
		"--memory=" + strconv.Itoa(oomContainerMemoryMB) + "m",
		"--memory-swap=" + strconv.Itoa(oomContainerMemoryMB) + "m",
		"-v", b.dir + ":" + b.dir,
		"-e", "BENCH_STRATEGY=" + b.strategy,
		"-e", "BENCH_ENDPOINT=" + b.endpoint,
		"-e", "BENCH_READY_DIR=" + b.dir,
		"-e", "CONFIG_FILE=" + b.configPath(oomWorkerID),
		"-e", "HOME=" + b.dir,
		"alpine:3.21",
		filepath.Join(b.dir, linuxWorkerBin),
		"-serve",
		"-worker-id", oomWorkerID,
		"-state-file", filepath.Join(b.dir, oomWorkerID+".json"),
		"-cache-dir", cacheDir,
	}
	out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("start oom container %s: %w: %s", name, err, strings.TrimSpace(string(out)))
	}
	if err = poll(ctx, 30*time.Second, func() (bool, error) {
		state, stateErr := b.runtime(oomWorkerID)
		if stateErr != nil || !state.Ready || state.WorkerID != oomWorkerID || state.PID <= 0 {
			return false, nil
		}
		data, readErr := os.ReadFile(probe.ReadyPath(b.dir, state.PID))
		return readErr == nil && len(data) > 0, nil
	}); err != nil {
		return name, fmt.Errorf("oom container ready: %w", err)
	}
	return name, nil
}

func (b *bench) pinContainerWorker(ctx context.Context, sessionUUID string) error {
	client, err := redisclient.Open(ctx, b.redisURL)
	if err != nil {
		return err
	}
	defer client.Close()
	state, err := b.runtime(oomWorkerID)
	if err != nil {
		return err
	}
	incarnation, err := os.ReadFile(probe.ReadyPath(b.dir, state.PID))
	if err != nil || len(incarnation) == 0 {
		return errors.Join(err, errors.New("missing oom container incarnation"))
	}
	entry := harnessworker.AffinityEntry{
		WorkerID:    oomWorkerID,
		Incarnation: string(incarnation),
		UpdatedAt:   time.Now(),
	}
	return harnessworker.NewRedisAffinityStore(client).Set(ctx, sessionUUID, entry)
}

func (b *bench) awaitContainerOOM(ctx context.Context, container string) (bool, int, error) {
	var oomKilled bool
	var exitCode int
	err := poll(ctx, 45*time.Second, func() (bool, error) {
		out, inspectErr := exec.CommandContext(ctx, "docker", "inspect", "--format", "{{.State.Running}} {{.State.OOMKilled}} {{.State.ExitCode}}", container).Output()
		if inspectErr != nil {
			return false, inspectErr
		}
		fields := strings.Fields(string(out))
		if len(fields) != 3 {
			return false, nil
		}
		if fields[0] == "true" {
			return false, nil
		}
		oomKilled = fields[1] == "true"
		code, parseErr := strconv.Atoi(fields[2])
		if parseErr != nil {
			return false, parseErr
		}
		exitCode = code
		return true, nil
	})
	return oomKilled, exitCode, err
}

func awaitSurvivorClaim(ctx context.Context, t *trial, survivorPIDs []int) (probe.Event, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	for {
		e, err := t.wait(ctx, "claim", 90*time.Second)
		if err != nil {
			return e, err
		}
		if slices.Contains(survivorPIDs, e.PID) {
			return e, nil
		}
	}
}

type oomLoadState struct {
	loadWG        sync.WaitGroup
	multiTurnWG   sync.WaitGroup
	loadVerified  atomic.Int32
	loadMissed    atomic.Int32
	multiVerified atomic.Int32
	errMu         sync.Mutex
	err           error
}

func (o *oomLoadState) recordErr(err error) {
	if err == nil {
		return
	}
	o.errMu.Lock()
	o.err = errors.Join(o.err, err)
	o.errMu.Unlock()
}

func (b *bench) prepareOOMSessions(ctx context.Context, loadTotal int, pID string) ([]db.Session, []db.Session, db.Session, *trial, db.Session, *trial, error) {
	loadSessions := make([]db.Session, loadTotal)
	multiSessions := make([]db.Session, oomMultiTurnCount)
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
		return nil, nil, db.Session{}, nil, db.Session{}, nil, err
	}
	prefix := pID[:min(2, len(pID))]
	victimSess, err := b.session(ctx, b.agent, "")
	if err != nil {
		return nil, nil, db.Session{}, nil, db.Session{}, nil, err
	}
	victimID := fmt.Sprintf("c%s%012x", prefix, time.Now().UnixNano()&0xffffffffffff)
	victimTrial := newTrial(largePayloadTask(victimID, oomVictimFault, 1, oomPayloadBytes))
	b.sim.active.Store(victimSess.UUID, victimTrial)
	b.sim.active.Store(victimID, victimTrial)
	spikeSess, err := b.session(ctx, b.agent, "")
	if err != nil {
		return nil, nil, db.Session{}, nil, db.Session{}, nil, err
	}
	spikeID := fmt.Sprintf("d%s%012x", prefix, time.Now().UnixNano()&0xffffffffffff)
	spikeTrial := newTrial(largePayloadTask(spikeID, oomSpikeFault, 1, oomPayloadBytes))
	b.sim.active.Store(spikeSess.UUID, spikeTrial)
	b.sim.active.Store(spikeID, spikeTrial)
	return loadSessions, multiSessions, victimSess, victimTrial, spikeSess, spikeTrial, nil
}

func (b *bench) startOOMLoad(ctx context.Context, o *oomLoadState, loadSessions, multiSessions []db.Session, rate int, prefix string) {
	interval := time.Second / time.Duration(rate)
	start := time.Now()
	o.loadWG.Go(func() {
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
				id := fmt.Sprintf("a%s%04x", prefix, i)
				tr := newTrial(largePayloadTask(id, "baseline", 1, oomPayloadBytes))
				tr.release()
				b.sim.active.Store(sess.UUID, tr)
				b.sim.active.Store(id, tr)
				defer b.sim.active.Delete(sess.UUID)
				defer b.sim.active.Delete(id)
				path := "/v1/sessions/" + sess.ExternalID
				key := fmt.Sprintf("oom-%s-%04d", prefix, i)
				receipt, err := b.submitWithKey(ctx, path, key, tr.Inputs[0])
				if err != nil {
					o.loadMissed.Add(1)
					o.recordErr(err)
					return
				}
				again, err := b.submitWithKey(ctx, path, key, tr.Inputs[0])
				if err != nil || again != receipt {
					o.loadMissed.Add(1)
					o.recordErr(errors.Join(err, errors.New("oom load receipt mismatch")))
					return
				}
				if err = b.verify(ctx, tr, sess, []string{receipt}); err != nil {
					o.loadMissed.Add(1)
					o.recordErr(err)
					return
				}
				o.loadVerified.Add(1)
			})
		}
		reqWG.Wait()
	})
	for i, sess := range multiSessions {
		o.multiTurnWG.Go(func() {
			id := fmt.Sprintf("b%s%02x%08x", prefix, i, time.Now().UnixNano()&0xffffffff)
			tr := newTrial(largePayloadTask(id, "baseline", 3, oomPayloadBytes))
			tr.release()
			b.sim.active.Store(sess.UUID, tr)
			b.sim.active.Store(id, tr)
			defer b.sim.active.Delete(sess.UUID)
			defer b.sim.active.Delete(id)
			path := "/v1/sessions/" + sess.ExternalID
			var ids []string
			for turn := range 3 {
				key := fmt.Sprintf("oom-mt-%s-%d-%d", prefix, i, turn)
				rec, err := b.submitWithKey(ctx, path, key, tr.Inputs[turn])
				if err != nil {
					o.recordErr(fmt.Errorf("multi-turn %d turn %d: %w", i, turn+1, err))
					return
				}
				ids = append(ids, rec)
				step := newTrial(plan{ID: id, Fault: "baseline", Turns: turn + 1, Inputs: tr.Inputs[:turn+1], Expected: tr.Expected[:turn+1]})
				step.release()
				if err = b.verify(ctx, step, sess, ids); err != nil {
					o.recordErr(fmt.Errorf("multi-turn %d verify %d: %w", i, turn+1, err))
					return
				}
			}
			o.multiVerified.Add(1)
		})
	}
}

func (b *bench) survivorWorkerPIDs() []int {
	pids := make([]int, 0, 3)
	for i := 1; i <= 3; i++ {
		if pid := b.findProcessPID(fmt.Sprintf("w%d", i)); pid > 0 {
			pids = append(pids, pid)
		}
	}
	return pids
}

func (b *bench) runOOM(ctx context.Context, s *suite) error {
	survivorPIDs := b.survivorWorkerPIDs()
	if len(survivorPIDs) != 3 {
		return fmt.Errorf("expected 3 host survivor workers, got %d", len(survivorPIDs))
	}
	if err := b.sample(ctx, s, "oom-before"); err != nil {
		return err
	}
	container, err := b.startOOMContainer(ctx)
	if err != nil {
		return err
	}
	b.oomContainer = container
	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_, _ = exec.CommandContext(cleanCtx, "docker", "rm", "-f", container).CombinedOutput()
	}()
	p := s.Tasks[0]
	proof := &oomProof{
		ContainerName:          container,
		ContainerMemoryLimitMB: oomContainerMemoryMB,
		SurvivorGOMEMLIMIT:     oomSurvivorMemoryLimit,
		PayloadBytes:           oomPayloadBytes,
		LoadRate:               s.Rate,
		LoadTotal:              s.Rate * oomLoadSeconds,
	}
	loadSessions, multiSessions, victimSess, victimTrial, spikeSess, spikeTrial, err := b.prepareOOMSessions(ctx, proof.LoadTotal, p.ID)
	if err != nil {
		return err
	}
	defer func() {
		victimTrial.release()
		spikeTrial.release()
		b.sim.active.Delete(victimSess.UUID)
		b.sim.active.Delete(victimTrial.ID)
		b.sim.active.Delete(spikeSess.UUID)
		b.sim.active.Delete(spikeTrial.ID)
	}()
	sampleStop, sampleDone := b.startOOMSampler(ctx, s)
	load := &oomLoadState{}
	b.startOOMLoad(ctx, load, loadSessions, multiSessions, s.Rate, p.ID)
	mainTrial := newTrial(p)
	phaseErr := b.executeOOMFault(ctx, container, survivorPIDs, victimSess, victimTrial, spikeSess, spikeTrial, mainTrial, proof)
	load.loadWG.Wait()
	load.multiTurnWG.Wait()
	if phaseErr == nil {
		if canaryErr := b.canary(ctx, mainTrial, 1); canaryErr != nil {
			phaseErr = fmt.Errorf("after-oom canary: %w", canaryErr)
		} else {
			proof.AfterCanaryMS = mainTrial.canaries[1]
		}
	}
	sampleStop()
	<-sampleDone
	afterPIDs := b.survivorWorkerPIDs()
	proof.SurvivorsIntact = b.workersReady(3) && slices.Equal(survivorPIDs, afterPIDs)
	drainErr := b.drain(ctx)
	sampleErr := b.sample(ctx, s, "oom-after")
	summarizeOOMSamples(s.Samples, proof)
	proof.MultiTurnVerified = int(load.multiVerified.Load())
	proof.LoadVerified = int(load.loadVerified.Load())
	proof.LoadMissed = int(load.loadMissed.Load())
	load.errMu.Lock()
	loadErr := load.err
	load.errMu.Unlock()
	runErr := errors.Join(phaseErr, loadErr, drainErr, sampleErr)
	r := outcome{
		ID:         p.ID,
		Fault:      oomProfile,
		OOM:        proof,
		CanaryMS:   mainTrial.canaries,
		Hit:        runErr == nil && proof.valid(),
		DurationMS: int64(proof.LoadTotal) * 1000 / int64(s.Rate),
		RecoveryMS: proof.VictimRecoveryMS,
	}
	if runErr != nil {
		r.Failure = runErr.Error()
	}
	s.Results = append(s.Results, r)
	return runErr
}

func (b *bench) startOOMSampler(ctx context.Context, s *suite) (func(), <-chan struct{}) {
	sampleCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-sampleCtx.Done():
				return
			case <-ticker.C:
				_ = b.sample(sampleCtx, s, "oom-pressure")
			}
		}
	}()
	return cancel, done
}

func (b *bench) executeOOMFault(
	ctx context.Context,
	container string,
	survivorPIDs []int,
	victimSess db.Session,
	victimTrial *trial,
	spikeSess db.Session,
	spikeTrial *trial,
	mainTrial *trial,
	proof *oomProof,
) error {
	if err := b.pinContainerWorker(ctx, victimSess.UUID); err != nil {
		return fmt.Errorf("pin victim to oom container: %w", err)
	}
	victimRec, err := b.submitWithKey(ctx, "/v1/sessions/"+victimSess.ExternalID, "oom-victim-"+victimTrial.ID, victimTrial.Inputs[0])
	if err != nil {
		return err
	}
	if _, err = victimTrial.wait(ctx, "claim", 20*time.Second); err != nil {
		return fmt.Errorf("victim claim: %w", err)
	}
	if _, err = victimTrial.wait(ctx, "partial", 15*time.Second); err != nil {
		return fmt.Errorf("victim partial: %w", err)
	}
	if err = b.pinContainerWorker(ctx, spikeSess.UUID); err != nil {
		return fmt.Errorf("pin spike to oom container: %w", err)
	}
	spikeRec, err := b.submitWithKey(ctx, "/v1/sessions/"+spikeSess.ExternalID, "oom-spike-"+spikeTrial.ID, spikeTrial.Inputs[0])
	if err != nil {
		return err
	}
	oomKilled, exitCode, err := b.awaitContainerOOM(ctx, container)
	if err != nil {
		return fmt.Errorf("await container oom: %w", err)
	}
	proof.OOMKilled = oomKilled
	proof.OOMExitCode = exitCode
	proof.OOMAt = time.Now()
	b.sim.log.add("faults", mainTrial.ID, fmt.Sprintf("container %s oom_killed=%t exit=%d", container, oomKilled, exitCode))
	victimTrial.release()
	if err = b.canary(ctx, mainTrial, 0); err != nil {
		return fmt.Errorf("during-oom canary: %w", err)
	}
	proof.DuringCanaryMS = mainTrial.canaries[0]
	takeover, err := awaitSurvivorClaim(ctx, victimTrial, survivorPIDs)
	if err != nil {
		return fmt.Errorf("victim takeover claim: %w", err)
	}
	if err = b.verify(ctx, victimTrial, victimSess, []string{victimRec}); err != nil {
		return fmt.Errorf("victim verify: %w", err)
	}
	proof.VictimTakeoverPID = takeover.PID
	proof.VictimHandoffEpoch = victimTrial.finalEpoch
	proof.VictimRecoveryMS = time.Since(proof.OOMAt).Milliseconds()
	if err = b.verify(ctx, spikeTrial, spikeSess, []string{spikeRec}); err != nil {
		return fmt.Errorf("spike verify: %w", err)
	}
	proof.SpikeRecovered = true
	proof.SpikeHandoffEpoch = spikeTrial.finalEpoch
	return nil
}

func summarizeOOMSamples(samples []resources, proof *oomProof) {
	if len(samples) == 0 {
		return
	}
	proof.BeforeRSSKiB = samples[0].WorkerRSSKiB
	proof.AfterRSSKiB = samples[len(samples)-1].WorkerRSSKiB
	for _, sample := range samples {
		proof.PeakRSSKiB = max(proof.PeakRSSKiB, sample.WorkerRSSKiB)
		proof.PeakMemoryCacheBytes = max(proof.PeakMemoryCacheBytes, sample.MemoryCacheBytes)
		proof.PeakDiskCacheBytes = max(proof.PeakDiskCacheBytes, sample.DiskCacheBytes)
	}
}

func (s *suite) checkOOM() error {
	if len(s.Tasks) != 1 || len(s.Results) != 1 {
		return errors.New("incomplete oom suite")
	}
	r := s.Results[0]
	if r.Fault != oomProfile || !r.OOM.valid() || len(r.CanaryMS) != 2 {
		return errors.New("missing oom proof")
	}
	return nil
}

func (s *suite) oomReport() string {
	if s.Profile != oomProfile || len(s.Results) == 0 || s.Results[0].OOM == nil {
		return ""
	}
	p := s.Results[0].OOM
	return fmt.Sprintf("\n### Worker OOM & memory pressure\n\n- Container %s (limit=%dMiB): oom_killed=%t exit_code=%d\n- Victim handoff: pid=%d epoch=%d recovery=%d ms · Spike recovered=%t epoch=%d\n- Survivors (GOMEMLIMIT=%s, intact=%t): RSS (KiB) before=%d peak=%d after=%d · cache mem=%d B disk=%d B\n- Large-payload (%d B) load: %d/%d verified (%d missed) · Multi-turn (3 turns): %d/6 · Canary: [%d %d] ms\n",
		p.ContainerName, p.ContainerMemoryLimitMB, p.OOMKilled, p.OOMExitCode,
		p.VictimTakeoverPID, p.VictimHandoffEpoch, p.VictimRecoveryMS, p.SpikeRecovered, p.SpikeHandoffEpoch,
		p.SurvivorGOMEMLIMIT, p.SurvivorsIntact, p.BeforeRSSKiB, p.PeakRSSKiB, p.AfterRSSKiB, p.PeakMemoryCacheBytes, p.PeakDiskCacheBytes,
		p.PayloadBytes, p.LoadVerified, p.LoadTotal, p.LoadMissed, p.MultiTurnVerified, p.DuringCanaryMS, p.AfterCanaryMS)
}
