package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/harnessworker"
)

type bench struct {
	sandboxService *codesessions.Service
	resumeLoad     func()
	*stack
	api
	sim     *simulator
	js      jetstream.JetStream
	conn    *nats.Conn
	stream  jetstream.Stream
	queues  []jetstream.Stream
	ackWait time.Duration
	tools   map[string]string
	vault   string
	kv      jetstream.KeyValue
}

func (s *stack) applySuite(suite *suite) {
	s.withPeer = suite.Profile == sseProfile
	s.strategy = suite.Strategy
	s.compaction = suite.Profile == "compaction" || suite.chainProfile()
	s.sandboxLoss = suite.Profile == "sandbox-loss" || suite.Profile == "sandbox-cancel" || suite.Profile == "sandbox-batch" || s.compaction
	s.toolLoss = suite.Profile == "tool-loss"
	s.webhook = suite.Profile == hookProfile
	s.ledger = suite.ledgerProfile()
	s.priced = suite.Profile == pricedProfile
	s.settlement = suite.Profile == settlementProfile || s.ledger
	s.responseLoss = suite.Profile == "response-loss" || s.webhook || s.settlement
	s.loadedInfra = suite.Profile == "infra-load"
	if suite.Profile == "infra" || suite.Profile == "infra-load" {
		s.services = map[string]*partitionLink{}
	}
	if suite.Profile == "partition" {
		s.links = map[string]*workerLinks{}
	}
	if len(suite.Tasks) > 0 && claimWindowCase(suite.Tasks[0].Fault) {
		s.pauseClaim = suite.Tasks[0].Fault
	}
	s.traceShutdown = suite.Profile == "crash" || slices.ContainsFunc(suite.Tasks, func(p plan) bool { return p.Fault == "graceful" || p.Fault == "rolling" })
	s.recoveryOnly = suite.RecoveryOnly
}

func execute(ctx context.Context, s *stack, suite *suite) error {
	dir := filepath.Dir(s.dir)
	sim := &simulator{log: &ledger{dir: dir}}
	server := httptest.NewServer(sim)
	defer server.Close()
	s.endpoint = server.URL
	s.applySuite(suite)
	defer s.closeLinks()
	cfg, err := s.boot(ctx)
	if err != nil {
		for _, name := range []string{"server", "w1"} {
			if data, e := os.ReadFile(filepath.Join(s.dir, name+".log")); e == nil {
				fmt.Fprintln(os.Stderr, string(data[max(0, len(data)-700):]))
			}
		}
		return err
	}
	database, err := db.OpenExisting(ctx, cfg, nil)
	if err != nil {
		return err
	}
	defer database.Close()
	conn, err := nats.Connect(cfg.NATS.URL)
	if err != nil {
		return err
	}
	defer conn.Close()
	js, err := jetstream.New(conn)
	if err != nil {
		return err
	}
	b := &bench{js: js, conn: conn, stack: s, sim: sim, api: api{base: s.url, database: database}}
	if b.stream, err = js.Stream(ctx, "OMA_HARNESS_TURNS"); err != nil {
		return err
	}
	for _, name := range []string{harnessworker.ResumesStreamName, harnessworker.ToolExecuteStreamName, harnessworker.ToolEventsStreamName} {
		queue, e := js.Stream(ctx, name)
		if e != nil {
			return e
		}
		b.queues = append(b.queues, queue)
	}
	if b.kv, err = js.KeyValue(ctx, "OMA_HARNESS_WORKERS"); err != nil {
		return err
	}
	if err = b.ready(ctx); err != nil {
		return err
	}
	if err = b.setup(ctx, cfg, s.endpoint); err != nil {
		return err
	}
	if err = b.record(ctx, dir, suite); err != nil {
		return err
	}
	if s.sandboxLoss {
		if err = b.prepareSandbox(ctx, cfg); err != nil {
			return err
		}
	}
	if needsTools(suite) {
		if err = b.prepareTools(ctx); err != nil {
			sim.log.mu.Lock()
			defer sim.log.mu.Unlock()
			return fmt.Errorf("MCP preflight blocked: %w", errors.Join(err, sim.log.err))
		}
	}
	suite.MCPPreflight = needsTools(suite)
	observe := s.services != nil || suite.Profile == "partition" || suite.Profile == "crash" || suite.Profile == "soak" || slices.ContainsFunc(suite.Tasks, func(p plan) bool { return slices.Contains(v3Cases, p.Fault) })
	if observe {
		if err = b.sample(ctx, suite, "start"); err != nil {
			return err
		}
	}
	err = b.runCases(ctx, suite)
	suite.KVCache = sim.kvCache.snapshot()
	if err == nil && len(suite.Tasks) > 0 {
		now := time.Now()
		suite.ConvergedAt = &now
	}
	if observe {
		err = errors.Join(err, b.sample(ctx, suite, "end"))
	}
	if suite.Traffic != nil {
		err = errors.Join(err, suite.Traffic.readScans(dir))
	}
	if err == nil && suite.MCPPreflight {
		err = auditEffects(dir, suite.Tasks)
	}
	sim.log.mu.Lock()
	defer sim.log.mu.Unlock()
	return errors.Join(err, sim.log.err)
}

func (b *bench) ready(ctx context.Context) error {
	return poll(ctx, 20*time.Second, func() (bool, error) {
		for _, p := range b.children {
			select {
			case <-p.done:
				return false, fmt.Errorf("%s exited unexpectedly", p.name)
			default:
			}
		}
		keys, err := b.kv.Keys(ctx)
		return len(keys) == 3, ignoreEmpty(err)
	})
}
func ignoreEmpty(err error) error {
	if errors.Is(err, jetstream.ErrNoKeysFound) {
		return nil
	}
	return err
}

func (b *bench) record(ctx context.Context, dir string, s *suite) error {
	info, err := b.stream.Info(ctx)
	if err != nil {
		return err
	}
	if info.Config.Replicas != 3 {
		return errors.New("expected three replicas")
	}
	sha, err := exec.CommandContext(ctx, "git", "rev-parse", "HEAD").Output()
	if err != nil {
		return err
	}
	evidence, err := b.manifest(ctx, s)
	if err != nil {
		return err
	}
	evidence["stream"] = info.Config
	evidence["commit"] = strings.TrimSpace(string(sha))
	if err = writeJSON(dir+"/manifest.json", evidence); err != nil {
		return err
	}
	f, err := os.Create(dir + "/tasks.jsonl")
	if err != nil {
		return err
	}
	defer f.Close()
	for _, p := range s.Tasks {
		if err = json.NewEncoder(f).Encode(p); err != nil {
			return err
		}
	}
	return f.Sync()
}

func (b *bench) runCases(ctx context.Context, s *suite) error {
	if s.Profile == hookProfile {
		return b.runHooks(ctx, s)
	}
	if s.Profile == "compaction" || s.chainProfile() {
		return b.runCompact(ctx, s)
	}
	if s.Profile == "sandbox-batch" {
		return b.runBatches(ctx, s)
	}
	if s.Profile == "sandbox-cancel" {
		return b.runSandboxCancel(ctx, s)
	}
	if s.Profile == "sandbox-loss" {
		return b.runSandboxLoss(ctx, s)
	}
	if s.Profile == "tool-loss" {
		return b.runSerialFaults(ctx, s)
	}
	if s.Profile == "response-loss" || b.settlement {
		return b.runLoss(ctx, s)
	}
	if s.Profile == "soak" {
		if err := b.soak(ctx, s); err != nil {
			return err
		}
		return b.drain(ctx)
	}
	var err error
	if s.Profile == "infra-load" {
		return b.runOutages(ctx, s)
	}
	if s.Rate > 0 {
		err = b.runLoaded(ctx, s)
		if s.Profile == "crash" {
			return errors.Join(err, b.drain(ctx))
		}
	} else {
		err = b.runPlans(ctx, s)
	}
	if err != nil {
		return err
	}
	if len(s.Tasks) > 0 {
		return b.drain(ctx)
	}
	return b.ready(ctx)
}

func (b *bench) runPlans(ctx context.Context, s *suite) error {
	limit := map[string]int{"smoke": 3, "standard": 20, "release": 100}[s.Profile]
	for start := 0; start < len(s.Tasks); {
		end := start + 1
		if s.Tasks[start].Fault == "baseline" {
			for end < len(s.Tasks) && end-start < limit && s.Tasks[end].Fault == "baseline" {
				end++
			}
		}
		if err := b.batch(ctx, s, s.Tasks[start:end]); err != nil {
			return err
		}
		if s.Profile == "infra" || s.Profile == "partition" || s.Profile == "crash" || slices.Contains(v3Cases, s.Tasks[start].Fault) {
			if err := b.sample(ctx, s, s.Tasks[start].ID); err != nil {
				return err
			}
		}
		start = end
	}
	return nil
}

func (b *bench) batch(ctx context.Context, s *suite, plans []plan) error {
	var wg sync.WaitGroup
	results := make([]outcome, len(plans))
	errs := make([]error, len(plans))
	for i, p := range plans {
		wg.Go(func() {
			r, err := b.runOne(ctx, p)
			results[i] = r
			if err != nil {
				errs[i] = fmt.Errorf("%s %s: %w", p.ID, p.Fault, err)
			}
		})
	}
	wg.Wait()
	s.Results = append(s.Results, results...)
	return errors.Join(errs...)
}

func (b *bench) runOne(ctx context.Context, p plan) (r outcome, err error) {
	t := newTrial(p)
	ctx, cancel := context.WithTimeout(ctx, 210*time.Second)
	defer cancel()
	defer t.release()
	if !p.Traffic {
		fmt.Println(p.ID, p.Fault, p.Turns)
	}
	defer func() {
		r.ID, r.Fault = p.ID, p.Fault
		if p.Traffic {
			t.mu.Lock()
			r.Publications = publicationStats(t.eventsSeen)
			t.mu.Unlock()
		}
		r.Phases = t.summary()
		r.DurationMS = time.Since(t.started).Milliseconds()
		if err != nil {
			r.Failure = err.Error()
		}
	}()
	if p.isSandbox() || p.compactCase() {
		return b.runV2(ctx, t)
	}
	if isInfra(p.Fault) || slices.Contains(partitionCases, p.Fault) || slices.Contains(crashCases, p.Fault) || claimWindowCase(p.Fault) || p.Fault == "graceful" || slices.Contains(v3Cases, p.Fault) || slices.Contains(v2Cases, p.Fault) || isTool(p.Fault) {
		return b.runV2(ctx, t)
	}
	session, err := b.session(ctx, b.agent, "")
	if err != nil {
		return r, err
	}
	b.sim.active.Store(session.UUID, t)
	b.sim.active.Store(p.ID, t)
	defer b.sim.active.Delete(p.ID)
	defer b.sim.active.Delete(session.UUID)
	path := "/v1/sessions/" + session.ExternalID
	var preview <-chan error
	if p.Fault == "F05" {
		preview, err = b.preview(ctx, path, t.Expected[0][:7])
		if err != nil {
			return r, err
		}
	}
	ids := make([]string, 0, p.Turns)
	for _, input := range p.Inputs {
		if p.Traffic {
			r.SubmittedAt = time.Now()
		}
		id, e := b.submit(ctx, path, input)
		if e != nil {
			return r, e
		}
		if p.Traffic {
			r.AcceptedAt = time.Now()
		}
		if len(ids) == 0 {
			again, err := b.submit(ctx, path, input)
			if err != nil || again != id {
				return r, errors.Join(err, errors.New("idempotent receipt mismatch"))
			}
		}
		ids = append(ids, id)
		b.sim.log.add("observations", p.ID, id)
	}
	close(t.queued)
	at, err := b.inject(ctx, t, preview)
	if err != nil {
		return r, err
	}
	t.confirm(at)
	r.Hit = !at.IsZero()
	t.release()
	if !at.IsZero() {
		var stop context.CancelFunc
		ctx, stop = context.WithDeadline(ctx, at.Add(180*time.Second))
		defer stop()
	}
	err = b.verify(ctx, t, session, ids)
	if err == nil && p.Traffic {
		r.VerifiedAt = time.Now()
		r.Handoffs, err = t.awaitTrafficEvidence(ctx)
	}
	if r.Hit {
		r.RecoveryMS = time.Since(at).Milliseconds()
	}
	return r, err
}

func (b *bench) verify(ctx context.Context, t *trial, session db.Session, ids []string) error {
	path := "/v1/sessions/" + session.ExternalID
	last, err := b.database.GetSessionEvent(ctx, b.workspace, session.ExternalID, ids[len(ids)-1])
	if err != nil {
		return err
	}
	ref := db.HarnessTurnRef{UUID: last.UUID, OrganizationUUID: session.OrganizationUUID, WorkspaceUUID: session.WorkspaceUUID, SessionUUID: session.UUID, ThreadUUID: session.UUID}
	limit := 30 * time.Second
	if t.CrashLoad || b.toolLoss || t.Fault == "F10" || slices.Contains(v3Cases, t.Fault) {
		limit = 180 * time.Second
	}
	if err := poll(ctx, limit, func() (bool, error) {
		if _, found, err := b.database.FindHarnessTurn(ctx, ref); err != nil || found {
			return false, err
		}
		s, _, err := b.database.GetSession(ctx, b.workspace, session.ExternalID)
		if err != nil {
			return false, err
		}
		return s.Status == "idle", nil
	}); err != nil {
		return err
	}
	state, err := b.database.HarnessTurnState(ctx, ref)
	if err != nil || state != t.expectedTurn() {
		events, _ := b.call(ctx, path+"/events?order=asc&limit=100", "", nil)
		b.sim.log.add("observations", t.ID, events.Data)
		return errors.Join(err, fmt.Errorf("unexpected final state %q", state))
	}
	t.completed = time.Now()
	t.finalTurn = ref.UUID
	thread, ok, err := b.database.GetPrimarySessionThreadExternalID(ctx, b.workspace, session.ExternalID)
	if err != nil || !ok {
		return errors.Join(err, errors.New("missing primary thread"))
	}
	var prev []string
	for i, prefix := range []string{path, path + "/threads/" + thread} {
		history, err := b.eventHistory(ctx, prefix)
		if err != nil {
			return err
		}
		b.sim.log.add("observations", t.ID, history)
		if err = t.checkToolEvents(history); err != nil {
			return err
		}
		replies, err := checkHistory(t.plan, ids, history, i > 0)
		if err != nil {
			return fmt.Errorf("history %d: %w", i, err)
		}
		if i > 0 && !slices.Equal(prev, replies) {
			return errors.New("thread history diverged")
		}
		prev = replies
	}
	if t.Fault == "F05" {
		if err = b.reconnect(ctx, path, ids[0], prev, t.Expected); err != nil {
			return err
		}
		b.sim.log.add("observations", t.ID, "SSE replay matched")
	}
	return nil
}

func (t *trial) checkToolEvents(events []event) error {
	switch {
	case t.Fault == "F13":
		return checkChild(t.ID, events)
	case t.compact != nil:
		return t.compact.history(t.plan, events)
	case t.batchProof != nil:
		if err := t.batchProof.history(t.plan, events); err != nil {
			return err
		}
		t.batchProof.Histories++
	case t.sandbox != nil:
		if err := checkSandboxEvents(t.plan, events); err != nil {
			return err
		}
		t.sandbox.Histories++
	case isTool(t.Fault):
		return checkTools(t.plan, events)
	}
	return nil
}
