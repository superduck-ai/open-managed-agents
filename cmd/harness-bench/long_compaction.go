package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/persistence/jsonl"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"golang.org/x/sync/errgroup"
)

const (
	longCompactionProfile     = "long-compaction"
	longCompactCompanionFault = "long-compaction-companion"
	longCompactLoadFault      = "long-compaction-load"
	longCompactModelID        = "claude-compact-96k"
	longCompactProviderSlug   = "compact"
	longCompactTurns          = 60
	longCompactCompanionCount = 2
	longCompactCompanionTurns = 16
	longCompactLoadSeconds    = 60
	longCompactPadChars       = 11500
	longCompactSSEAnchorTurn  = 30
)

var (
	longCompactSumPattern  = regexp.MustCompile(`LC-SUM-([a-f0-9]+)-R([1-9][0-9]*)-PREV-(0|[1-9][0-9]*)-UPTO-(0|[1-9][0-9]*)`)
	longCompactUserPattern = regexp.MustCompile(`BENCH-([a-f0-9]+)-([1-9][0-9]*)`)
	longCompactAsstPattern = regexp.MustCompile(`OK-[a-f0-9]{16}-LC-([a-f0-9]+)-([1-9][0-9]*)`)
	longCompactPadPattern  = regexp.MustCompile(`-LC-([a-f0-9]+)-`)
)

type longCompactProof struct {
	TurnsCompleted               int
	Compactions                  int
	ProactiveCompactions         int
	ReactiveCompactions          int
	SummaryRequests              int
	MaxMessagesToLLM             int
	ColdSwitchWorker             string
	ColdSwitchDone               bool
	StaleL1SyncDelta             uint64
	StaleL2FileExisted           bool
	StaleL2SyncDelta             uint64
	MidCompactDeadPID            int
	MidCompactNewPID             int
	MidCompactEpoch              int64
	MidCompactTakeoverMS         int64
	PostCommitDeadPID            int
	PostCommitNewPID             int
	PostCommitEpoch              int64
	PostCommitTakeoverMS         int64
	PostCommitDuplicateSummaries int
	GracefulOldPID               int
	GracefulNewPID               int
	GracefulTakeoverMS           int64
	DistinctWorkers              int
	SessionEventPages            int
	ThreadEventPages             int
	SSEReplayVerified            bool
	CompanionVerified            int
	CompanionCompactions         []int
	DuringCanaryMS               int64
	AfterCanaryMS                int64
	LoadRate                     int
	LoadTotal                    int
	LoadVerified                 int
	LoadMissed                   int
}

func (p *longCompactProof) valid() bool {
	if p == nil || p.TurnsCompleted != longCompactTurns {
		return false
	}
	if p.Compactions < 9 || p.ProactiveCompactions < 8 || p.ReactiveCompactions != 1 || p.ProactiveCompactions+p.ReactiveCompactions != p.Compactions {
		return false
	}
	if p.SummaryRequests != p.Compactions+1 || p.MaxMessagesToLLM <= 0 || p.MaxMessagesToLLM >= 40 {
		return false
	}
	if !p.ColdSwitchDone || p.ColdSwitchWorker == "" || p.StaleL1SyncDelta < 1 || !p.StaleL2FileExisted || p.StaleL2SyncDelta < 1 {
		return false
	}
	if !p.validCrashHandoffs() || !p.validCompanionAndLoad() {
		return false
	}
	return p.DistinctWorkers >= 2 && p.SessionEventPages >= 2 && p.ThreadEventPages >= 2 && p.SSEReplayVerified
}

func (p *longCompactProof) validCrashHandoffs() bool {
	if p.MidCompactDeadPID <= 0 || p.MidCompactNewPID <= 0 || p.MidCompactNewPID == p.MidCompactDeadPID || p.MidCompactEpoch < 2 || p.MidCompactTakeoverMS <= 0 {
		return false
	}
	if p.PostCommitDeadPID <= 0 || p.PostCommitNewPID <= 0 || p.PostCommitNewPID == p.PostCommitDeadPID || p.PostCommitEpoch < 2 || p.PostCommitTakeoverMS <= 0 || p.PostCommitDuplicateSummaries != 0 {
		return false
	}
	return p.GracefulOldPID > 0 && p.GracefulNewPID > 0 && p.GracefulNewPID != p.GracefulOldPID && p.GracefulTakeoverMS > 0
}

func (p *longCompactProof) validCompanionAndLoad() bool {
	if p.CompanionVerified != longCompactCompanionCount || len(p.CompanionCompactions) != longCompactCompanionCount {
		return false
	}
	for _, n := range p.CompanionCompactions {
		if n < 2 {
			return false
		}
	}
	if p.DuringCanaryMS <= 0 || p.AfterCanaryMS <= 0 {
		return false
	}
	return p.LoadRate > 0 && p.LoadTotal == p.LoadRate*longCompactLoadSeconds && p.LoadVerified == p.LoadTotal && p.LoadMissed == 0
}

type longCompactState struct {
	mu               sync.Mutex
	summaryReqs      atomic.Int32
	committedRound   atomic.Int32
	committedUpTo    int
	maxMsgs          int
	summaries        map[int]string
	midPauseArmed    atomic.Bool
	midGate          chan struct{}
	overflowTurn     atomic.Int32
	overflowFired    atomic.Bool
	overflowPrev     atomic.Int32
	postCommitPaused atomic.Bool
	postCommitGate   chan struct{}
	gracefulTurn     atomic.Int32
	gracefulPaused   atomic.Bool
	gracefulGate     chan struct{}
}

func newLongCompactState() *longCompactState {
	return &longCompactState{
		summaries:      map[int]string{},
		midGate:        make(chan struct{}),
		postCommitGate: make(chan struct{}),
		gracefulGate:   make(chan struct{}),
	}
}

func (s *longCompactState) releaseAll() {
	for _, ch := range []chan struct{}{s.midGate, s.postCommitGate, s.gracefulGate} {
		select {
		case <-ch:
		default:
			close(ch)
		}
	}
}

func (p plan) longCompactionCase() bool {
	return p.Fault == longCompactionProfile || p.Fault == longCompactCompanionFault
}

func longCompactTask(id, fault string, turns int) plan {
	p := task(id, fault, turns)
	for i := range p.Expected {
		p.Expected[i] = fmt.Sprintf("%s-LC-%s-%d-%s", p.Expected[i], id, i+1, deterministicPad(i+1, longCompactPadChars))
	}
	return p
}

func deterministicPad(turn, size int) string {
	token := fmt.Sprintf("%02x", turn%256)
	return strings.Repeat(token, (size+len(token)-1)/len(token))[:size]
}

func (s *simulator) longCompactTrial(messages []message) *trial {
	for _, m := range messages {
		if match := longCompactSumPattern.FindSubmatch(m.Content); len(match) > 1 {
			if v, ok := s.active.Load(string(match[1])); ok {
				return v.(*trial)
			}
		}
		if match := longCompactPadPattern.FindSubmatch(m.Content); len(match) > 1 {
			if v, ok := s.active.Load(string(match[1])); ok {
				return v.(*trial)
			}
		}
	}
	return nil
}

type parsedLongCompactReq struct {
	hasSummary   bool
	summaryRound int
	summaryUpTo  int
	summaryText  string
	indices      []int
}

func decodeLongCompactBlocks(raw json.RawMessage) ([]string, error) {
	var parts []block
	if err := json.Unmarshal(raw, &parts); err != nil {
		var text string
		if strErr := json.Unmarshal(raw, &text); strErr != nil {
			return nil, err
		}
		if text == "" {
			return nil, nil
		}
		return []string{text}, nil
	}
	var out []string
	for _, part := range parts {
		if part.Text != "" {
			out = append(out, part.Text)
		}
	}
	return out, nil
}

func parseLongCompactRequest(id string, messages []message) (parsedLongCompactReq, error) {
	var res parsedLongCompactReq
	for _, m := range messages {
		blocks, err := decodeLongCompactBlocks(m.Content)
		if err != nil {
			return res, err
		}
		for _, text := range blocks {
			if err := res.consumeMessage(id, m.Role, text); err != nil {
				return res, err
			}
		}
	}
	if len(res.indices) == 0 {
		return res, errors.New("empty long compaction message markers")
	}
	if res.indices[0] != res.summaryUpTo+1 {
		return res, fmt.Errorf("history start %d does not follow summary upTo %d", res.indices[0], res.summaryUpTo)
	}
	for i := 1; i < len(res.indices); i++ {
		if res.indices[i] != res.indices[i-1]+1 {
			return res, fmt.Errorf("non-contiguous history marker %d after %d", res.indices[i], res.indices[i-1])
		}
	}
	return res, nil
}

func (r *parsedLongCompactReq) consumeMessage(id, role, text string) error {
	sumHits := longCompactSumPattern.FindAllStringSubmatch(text, -1)
	if len(sumHits) > 1 {
		return errors.New("multiple summary markers in one message")
	}
	if len(sumHits) == 1 {
		return r.recordSummaryMarker(id, role, sumHits[0])
	}
	userHits := longCompactUserPattern.FindAllStringSubmatch(text, -1)
	asstHits := longCompactAsstPattern.FindAllStringSubmatch(text, -1)
	if len(userHits)+len(asstHits) > 1 {
		return errors.New("multiple turn markers in one message")
	}
	if len(userHits) == 1 {
		if role != "user" || userHits[0][1] != id {
			return errors.New("user marker role or session mismatch")
		}
		turn, _ := strconv.Atoi(userHits[0][2])
		r.indices = append(r.indices, 2*turn-1)
		return nil
	}
	if len(asstHits) == 1 {
		if role != "assistant" || asstHits[0][1] != id {
			return errors.New("assistant marker role or session mismatch")
		}
		turn, _ := strconv.Atoi(asstHits[0][2])
		r.indices = append(r.indices, 2*turn)
	}
	return nil
}

func (r *parsedLongCompactReq) recordSummaryMarker(id, role string, hit []string) error {
	if role != "user" || hit[1] != id {
		return errors.New("summary marker role or session mismatch")
	}
	if r.hasSummary || len(r.indices) > 0 {
		return errors.New("misplaced or duplicate summary marker")
	}
	round, _ := strconv.Atoi(hit[2])
	prev, _ := strconv.Atoi(hit[3])
	upTo, _ := strconv.Atoi(hit[4])
	if prev != round-1 || upTo <= 0 {
		return fmt.Errorf("invalid summary chain R%d PREV%d UPTO%d", round, prev, upTo)
	}
	r.hasSummary = true
	r.summaryRound = round
	r.summaryUpTo = upTo
	r.summaryText = hit[0]
	return nil
}

func (s *simulator) longCompactionModel(w http.ResponseWriter, r *http.Request, t *trial, rawBody []byte, messages []message) {
	lc := t.longCompact
	if lc == nil {
		s.log.fail(errors.New("missing longCompact state"))
		w.WriteHeader(500)
		return
	}
	reject := func(reason string) {
		s.log.fail(fmt.Errorf("%s: %s", t.ID, reason))
		s.log.add("observations", t.ID, reason)
		w.WriteHeader(400)
	}
	t.lastInputTokens.Store(max(int64(10), int64(len(rawBody))/4+3200))
	parsed, err := parseLongCompactRequest(t.ID, messages)
	if err != nil {
		reject(err.Error())
		return
	}
	if err := lc.verifySummaryConsistency(parsed); err != nil {
		reject(err.Error())
		return
	}
	if strings.Contains(string(rawBody), "CONTEXT CHECKPOINT COMPACTION") {
		s.handleLongCompactSummary(w, r, t, lc, parsed)
		return
	}
	s.handleLongCompactTurn(w, r, t, lc, len(messages), parsed)
}

func (s *longCompactState) verifySummaryConsistency(parsed parsedLongCompactReq) error {
	committed := int(s.committedRound.Load())
	if parsed.summaryRound < committed {
		return fmt.Errorf("stale summary round %d < committed %d", parsed.summaryRound, committed)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if parsed.hasSummary {
		want, ok := s.summaries[parsed.summaryRound]
		if !ok || parsed.summaryText != want {
			return fmt.Errorf("unexpected summary text round %d: %q", parsed.summaryRound, parsed.summaryText)
		}
	}
	return nil
}

func (s *simulator) handleLongCompactSummary(w http.ResponseWriter, r *http.Request, t *trial, lc *longCompactState, parsed parsedLongCompactReq) {
	lc.summaryReqs.Add(1)
	nextRound := parsed.summaryRound + 1
	upTo := parsed.indices[len(parsed.indices)-1]
	summary := fmt.Sprintf("LC-SUM-%s-R%d-PREV-%d-UPTO-%d", t.ID, nextRound, parsed.summaryRound, upTo)
	lc.mu.Lock()
	lc.summaries[nextRound] = summary
	lc.mu.Unlock()
	if lc.midPauseArmed.CompareAndSwap(true, false) {
		t.events <- probe.Event{Point: "lc-summary-paused"}
		select {
		case <-lc.midGate:
		case <-r.Context().Done():
			return
		}
	}
	s.sendAnswer(w, r, t, t.ID, summary)
}

func (s *simulator) handleLongCompactTurn(w http.ResponseWriter, r *http.Request, t *trial, lc *longCompactState, msgCount int, parsed parsedLongCompactReq) {
	lastIdx := parsed.indices[len(parsed.indices)-1]
	if lastIdx%2 != 1 {
		s.log.fail(fmt.Errorf("%s: turn request ended on assistant marker %d", t.ID, lastIdx))
		w.WriteHeader(400)
		return
	}
	turn := (lastIdx + 1) / 2
	if turn < 1 || turn > len(t.Expected) {
		s.log.fail(fmt.Errorf("%s: invalid turn %d", t.ID, turn))
		w.WriteHeader(400)
		return
	}
	lc.mu.Lock()
	if msgCount > lc.maxMsgs {
		lc.maxMsgs = msgCount
	}
	if int32(parsed.summaryRound) > lc.committedRound.Load() {
		lc.committedRound.Store(int32(parsed.summaryRound))
		lc.committedUpTo = parsed.summaryUpTo
	}
	lc.mu.Unlock()
	if lc.maybeFailOrPauseTurn(w, r, t, turn, parsed.summaryRound) {
		return
	}
	s.sendAnswer(w, r, t, t.ID, t.Expected[turn-1])
}

func (s *longCompactState) maybeFailOrPauseTurn(w http.ResponseWriter, r *http.Request, t *trial, turn, summaryRound int) bool {
	if int32(turn) == s.overflowTurn.Load() && s.overflowFired.CompareAndSwap(false, true) {
		s.overflowPrev.Store(int32(summaryRound))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(400)
		fmt.Fprint(w, `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 210000 tokens > 200000 maximum"}}`)
		return true
	}
	if int32(turn) == s.overflowTurn.Load() && int32(summaryRound) > s.overflowPrev.Load() && s.postCommitPaused.CompareAndSwap(false, true) {
		t.events <- probe.Event{Point: "lc-post-compact-paused"}
		select {
		case <-s.postCommitGate:
		case <-r.Context().Done():
			return true
		}
	}
	if int32(turn) == s.gracefulTurn.Load() && s.gracefulPaused.CompareAndSwap(false, true) {
		t.events <- probe.Event{Point: "lc-graceful-paused"}
		select {
		case <-s.gracefulGate:
		case <-r.Context().Done():
			return true
		}
	}
	return false
}

func (b *bench) createCompactAgent(ctx context.Context) (string, error) {
	providerPath := "/api/console/organizations/" + b.orgUUID + "/workspaces/default/llm_providers"
	_, err := b.call(ctx, providerPath, "", map[string]any{
		"name":        "CompactBench",
		"slug":        longCompactProviderSlug,
		"api_backend": "messages",
		"base_url":    b.endpoint,
		"api_key":     "local-only",
		"models": []map[string]any{{
			"id":                longCompactModelID,
			"context_window":    96000,
			"max_output_tokens": 4096,
		}},
	})
	if err != nil {
		return "", fmt.Errorf("create compact provider: %w", err)
	}
	agent, err := b.call(ctx, "/v1/agents", "", map[string]any{
		"name":  "CompactBench",
		"model": map[string]string{"id": longCompactProviderSlug + "/" + longCompactModelID},
	})
	if err != nil {
		return "", fmt.Errorf("create compact agent: %w", err)
	}
	return agent.ID, nil
}

type longCompactRunner struct {
	bench       *bench
	mainSess    db.Session
	mainPath    string
	mainTrial   *trial
	lc          *longCompactState
	proof       *longCompactProof
	turnIDs     []string
	nextTurn    int
	wmSeq       int64
	compactions int
	workersSeen map[string]bool
}

func (r *longCompactRunner) workerName(pid int) string {
	if p := r.bench.children[pid]; p != nil {
		return p.name
	}
	return ""
}

func (r *longCompactRunner) submitNextTurn(ctx context.Context) (string, string, error) {
	idx := r.nextTurn
	r.nextTurn++
	eventID, err := r.bench.submit(ctx, r.mainPath, r.mainTrial.Inputs[idx])
	if err != nil {
		return "", "", err
	}
	r.turnIDs = append(r.turnIDs, eventID)
	ev, err := r.bench.database.GetSessionEvent(ctx, r.bench.workspace, r.mainSess.ExternalID, eventID)
	if err != nil {
		return "", "", err
	}
	return ev.UUID, eventID, nil
}

func (r *longCompactRunner) waitTurnDone(ctx context.Context, turnUUID, pausePoint string) (probe.Event, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	var owner probe.Event
	for {
		select {
		case <-ctx.Done():
			return owner, false, fmt.Errorf("turn %s wait (%s): %w", turnUUID, pausePoint, ctx.Err())
		case e := <-r.mainTrial.events:
			if e.Point == "claim" && e.Lease.Ref.UUID == turnUUID {
				owner = e
				if name := r.workerName(e.PID); name != "" {
					r.workersSeen[name] = true
				}
			}
			if pausePoint != "" && e.Point == pausePoint {
				return owner, true, nil
			}
			if e.Lease.Ref.UUID == turnUUID && e.Point == "direct-end" {
				if e.SettledState == "completed" {
					return owner, false, nil
				}
				if e.SettledState != "" {
					return owner, false, fmt.Errorf("turn %s settled unexpectedly as %q", turnUUID, e.SettledState)
				}
			}
			if e.Lease.Ref.UUID == turnUUID && e.Point == "F07" {
				return owner, false, nil
			}
		}
	}
}

func (r *longCompactRunner) syncWatermark(ctx context.Context, owner probe.Event) error {
	wm, err := r.bench.readWatermark(ctx, r.mainTrial, owner)
	if err != nil {
		return err
	}
	if wm.CompactedThroughSeq > r.wmSeq {
		r.wmSeq = wm.CompactedThroughSeq
		r.compactions++
		r.lc.committedRound.Store(int32(r.compactions))
	}
	return nil
}

func (r *longCompactRunner) runTurn(ctx context.Context, expectWorker string) (probe.Event, error) {
	turnUUID, _, err := r.submitNextTurn(ctx)
	if err != nil {
		return probe.Event{}, err
	}
	owner, _, err := r.waitTurnDone(ctx, turnUUID, "")
	if err != nil {
		return owner, err
	}
	if expectWorker != "" && r.workerName(owner.PID) != expectWorker {
		return owner, fmt.Errorf("expected turn on %s, got %q (pid=%d)", expectWorker, r.workerName(owner.PID), owner.PID)
	}
	return owner, r.syncWatermark(ctx, owner)
}

func (r *longCompactRunner) runUntilCompactions(ctx context.Context, targetCompactions int, worker string) error {
	for r.compactions < targetCompactions {
		if r.nextTurn >= longCompactTurns {
			return fmt.Errorf("exhausted %d turns before reaching %d compactions (got %d)", longCompactTurns, targetCompactions, r.compactions)
		}
		if _, err := r.runTurn(ctx, worker); err != nil {
			return err
		}
	}
	return nil
}

func (r *longCompactRunner) syncCount(worker string) (uint64, error) {
	state, err := r.bench.runtime(worker)
	if err != nil {
		return 0, err
	}
	if state.HistoryCache == nil {
		return 0, nil
	}
	return state.HistoryCache.CompactionSyncs, nil
}

func (r *longCompactRunner) waitCompactionSync(ctx context.Context, worker string, before uint64) (uint64, error) {
	var after uint64
	err := poll(ctx, 5*time.Second, func() (bool, error) {
		cur, e := r.syncCount(worker)
		if e != nil {
			return false, nil
		}
		after = cur
		return after > before, nil
	})
	if err != nil {
		return 0, fmt.Errorf("%s compaction syncs stayed at %d: %w", worker, before, err)
	}
	return after - before, nil
}

func (r *longCompactRunner) runPhases1To3(ctx context.Context) error {
	if err := r.bench.pinCacheOwner(ctx, r.mainTrial, r.mainSess.UUID, "w1"); err != nil {
		return err
	}
	if err := r.runUntilCompactions(ctx, 2, "w1"); err != nil {
		return err
	}
	if _, err := r.runTurn(ctx, "w1"); err != nil {
		return err
	}
	if err := r.bench.pinCacheOwner(ctx, r.mainTrial, r.mainSess.UUID, "w2"); err != nil {
		return err
	}
	if _, err := r.runTurn(ctx, "w2"); err != nil {
		return err
	}
	r.proof.ColdSwitchWorker = "w2"
	r.proof.ColdSwitchDone = true
	if err := r.runUntilCompactions(ctx, 4, "w2"); err != nil {
		return err
	}
	w1SyncBefore, err := r.syncCount("w1")
	if err != nil {
		return err
	}
	if err := r.bench.pinCacheOwner(ctx, r.mainTrial, r.mainSess.UUID, "w1"); err != nil {
		return err
	}
	if _, err := r.runTurn(ctx, "w1"); err != nil {
		return err
	}
	delta, err := r.waitCompactionSync(ctx, "w1", w1SyncBefore)
	if err != nil {
		return err
	}
	r.proof.StaleL1SyncDelta = delta
	if err := r.runUntilCompactions(ctx, 5, "w1"); err != nil {
		return err
	}
	_, err = r.runTurn(ctx, "w1")
	return err
}

func (r *longCompactRunner) runPhase4MidCrash(ctx context.Context) error {
	r.lc.midPauseArmed.Store(true)
	var owner probe.Event
	var paused bool
	var turnUUID string
	for !paused {
		if r.nextTurn >= longCompactTurns-10 {
			return errors.New("mid-compaction pause did not trigger in time")
		}
		var err error
		turnUUID, _, err = r.submitNextTurn(ctx)
		if err != nil {
			return err
		}
		owner, paused, err = r.waitTurnDone(ctx, turnUUID, "lc-summary-paused")
		if err != nil {
			return err
		}
		if !paused {
			if err = r.syncWatermark(ctx, owner); err != nil {
				return err
			}
		}
	}
	wm, err := r.bench.readWatermark(ctx, r.mainTrial, owner)
	if err != nil || wm.CompactedThroughSeq != r.wmSeq {
		return errors.Join(err, fmt.Errorf("summary committed prematurely before crash: got %d want %d", wm.CompactedThroughSeq, r.wmSeq))
	}
	proc := r.bench.children[owner.PID]
	if proc == nil {
		return fmt.Errorf("missing mid-compaction owner pid=%d", owner.PID)
	}
	name := proc.name
	if err = proc.stop(); err != nil {
		return err
	}
	crashAt := time.Now()
	delete(r.bench.children, owner.PID)
	r.bench.sim.log.add("faults", r.mainTrial.ID, fmt.Sprintf("mid-compaction sigkill %s pid=%d", name, owner.PID))
	close(r.lc.midGate)
	if err = r.bench.canary(ctx, r.mainTrial, 0); err != nil {
		return fmt.Errorf("during-fault canary: %w", err)
	}
	r.proof.DuringCanaryMS = r.mainTrial.canaries[0]
	takeover, err := r.awaitTakeoverCompletion(ctx, turnUUID, owner.PID, owner.Lease.Epoch)
	if err != nil {
		return err
	}
	r.proof.MidCompactDeadPID = owner.PID
	r.proof.MidCompactNewPID = takeover.PID
	r.proof.MidCompactEpoch = takeover.Lease.Epoch
	r.proof.MidCompactTakeoverMS = time.Since(crashAt).Milliseconds()
	if err = r.syncWatermark(ctx, takeover); err != nil {
		return err
	}
	encoded := jsonl.EncodeThreadFilename(r.mainSess.UUID)
	l2Path := filepath.Join(r.bench.dir, "w1", encoded[:2], encoded+".jsonl.zstd")
	if info, statErr := os.Stat(l2Path); statErr == nil && info.Size() > 0 {
		r.proof.StaleL2FileExisted = true
	}
	if err = r.bench.start(ctx, name); err != nil {
		return err
	}
	return r.bench.membership(ctx, 3)
}

func (r *longCompactRunner) runPhase5PostCommitCrash(ctx context.Context) error {
	overflowTurn := r.nextTurn + 1
	r.lc.overflowTurn.Store(int32(overflowTurn))
	turnUUID, _, err := r.submitNextTurn(ctx)
	if err != nil {
		return err
	}
	owner, paused, err := r.waitTurnDone(ctx, turnUUID, "lc-post-compact-paused")
	if err != nil || !paused {
		return errors.Join(err, errors.New("post-commit reactive pause not hit"))
	}
	wm, err := r.bench.readWatermark(ctx, r.mainTrial, owner)
	if err != nil || wm.CompactedThroughSeq <= r.wmSeq {
		return errors.Join(err, fmt.Errorf("reactive summary did not commit before pause: got %d prior %d", wm.CompactedThroughSeq, r.wmSeq))
	}
	nextRound := r.compactions + 1
	r.lc.mu.Lock()
	wantText := r.lc.summaries[nextRound]
	r.lc.mu.Unlock()
	ref := owner.Lease.Ref
	summary, sumErr := r.bench.database.HarnessConversation(db.HarnessTurnLease{Ref: ref}).LoadLatestCompactionSummaryUpTo(ctx, cloudharness.ThreadID(ref.SessionUUID), nil)
	if sumErr != nil || summary == nil || wantText == "" || summary.Summary != compaction.FrameSummary(wantText) {
		return errors.Join(sumErr, fmt.Errorf("reactive summary mismatch: got %+v", summary))
	}
	r.wmSeq = wm.CompactedThroughSeq
	r.compactions = nextRound
	r.proof.ReactiveCompactions++
	reqsBefore := r.lc.summaryReqs.Load()
	proc := r.bench.children[owner.PID]
	if proc == nil {
		return fmt.Errorf("missing post-commit owner pid=%d", owner.PID)
	}
	name := proc.name
	if err = proc.stop(); err != nil {
		return err
	}
	crashAt := time.Now()
	delete(r.bench.children, owner.PID)
	r.bench.sim.log.add("faults", r.mainTrial.ID, fmt.Sprintf("post-commit sigkill %s pid=%d", name, owner.PID))
	close(r.lc.postCommitGate)
	takeover, err := r.awaitTakeoverCompletion(ctx, turnUUID, owner.PID, owner.Lease.Epoch)
	if err != nil {
		return err
	}
	r.proof.PostCommitDeadPID = owner.PID
	r.proof.PostCommitNewPID = takeover.PID
	r.proof.PostCommitEpoch = takeover.Lease.Epoch
	r.proof.PostCommitTakeoverMS = time.Since(crashAt).Milliseconds()
	r.proof.PostCommitDuplicateSummaries = int(r.lc.summaryReqs.Load() - reqsBefore)
	if err = r.bench.start(ctx, name); err != nil {
		return err
	}
	return r.bench.membership(ctx, 3)
}

func (r *longCompactRunner) runPhases6To7(ctx context.Context) error {
	if err := r.bench.pinCacheOwner(ctx, r.mainTrial, r.mainSess.UUID, "w3"); err != nil {
		return err
	}
	if err := r.runUntilCompactions(ctx, r.compactions+2, "w3"); err != nil {
		return err
	}
	w1Before, err := r.syncCount("w1")
	if err != nil {
		return err
	}
	if err := r.bench.pinCacheOwner(ctx, r.mainTrial, r.mainSess.UUID, "w1"); err != nil {
		return err
	}
	if _, err := r.runTurn(ctx, "w1"); err != nil {
		return err
	}
	delta, err := r.waitCompactionSync(ctx, "w1", w1Before)
	if err != nil {
		return err
	}
	r.proof.StaleL2SyncDelta = delta
	if _, err := r.runTurn(ctx, "w1"); err != nil {
		return err
	}
	if err := r.runGracefulHandoff(ctx); err != nil {
		return err
	}
	for r.nextTurn < longCompactTurns {
		if _, err := r.runTurn(ctx, ""); err != nil {
			return err
		}
	}
	return nil
}

func (r *longCompactRunner) runGracefulHandoff(ctx context.Context) error {
	r.lc.gracefulTurn.Store(int32(r.nextTurn + 1))
	turnUUID, _, err := r.submitNextTurn(ctx)
	if err != nil {
		return err
	}
	owner, paused, err := r.waitTurnDone(ctx, turnUUID, "lc-graceful-paused")
	if err != nil || !paused {
		return errors.Join(err, errors.New("graceful pause not hit"))
	}
	proc := r.bench.children[owner.PID]
	if proc == nil {
		return fmt.Errorf("missing graceful owner pid=%d", owner.PID)
	}
	name := proc.name
	if err = proc.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		return err
	}
	sigAt := time.Now()
	select {
	case <-proc.done:
		delete(r.bench.children, owner.PID)
		if proc.cmd.ProcessState == nil || !proc.cmd.ProcessState.Success() {
			return fmt.Errorf("graceful %s failed exit: %s", name, proc.cmd.ProcessState)
		}
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(30 * time.Second):
		return fmt.Errorf("graceful %s drain timeout", name)
	}
	close(r.lc.gracefulGate)
	takeover, err := r.awaitTakeoverCompletion(ctx, turnUUID, owner.PID, owner.Lease.Epoch)
	if err != nil {
		return err
	}
	r.proof.GracefulOldPID = owner.PID
	r.proof.GracefulNewPID = takeover.PID
	r.proof.GracefulTakeoverMS = time.Since(sigAt).Milliseconds()
	if err = r.syncWatermark(ctx, takeover); err != nil {
		return err
	}
	if err = r.bench.start(ctx, name); err != nil {
		return err
	}
	return r.bench.membership(ctx, 3)
}

func (r *longCompactRunner) awaitTakeoverCompletion(ctx context.Context, turnUUID string, deadPID int, deadEpoch int64) (probe.Event, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	var takeover probe.Event
	done := false
	for !done || takeover.PID == 0 {
		select {
		case <-ctx.Done():
			return takeover, fmt.Errorf("await takeover %s (dead=%d): %w", turnUUID, deadPID, ctx.Err())
		case e := <-r.mainTrial.events:
			if e.Lease.Ref.UUID != turnUUID {
				continue
			}
			if e.Point == "claim" && e.PID != deadPID && e.Lease.Epoch > deadEpoch {
				takeover = e
				if name := r.workerName(e.PID); name != "" {
					r.workersSeen[name] = true
				}
			}
			if (e.Point == "F07" || (e.Point == "direct-end" && e.SettledState == "completed")) && e.PID != deadPID {
				if takeover.PID == 0 {
					takeover = e
				}
				done = true
			}
		}
	}
	return takeover, nil
}

type longCompactBgState struct {
	loadWG       sync.WaitGroup
	companionWG  sync.WaitGroup
	verified     atomic.Int32
	missed       atomic.Int32
	compVerified atomic.Int32
	compCounts   []int
	compMu       sync.Mutex
	errMu        sync.Mutex
	err          error
}

func (s *longCompactBgState) recordErr(err error) {
	if err == nil {
		return
	}
	s.errMu.Lock()
	s.err = errors.Join(s.err, err)
	s.errMu.Unlock()
}

func (b *bench) startLongCompactBackground(
	ctx context.Context,
	bg *longCompactBgState,
	loadSessions, companionSessions []db.Session,
	compactAgent string,
	rate int,
	prefix string,
) {
	interval := time.Second / time.Duration(rate)
	start := time.Now()
	bg.loadWG.Go(func() {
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
				b.runLongCompactLoadItem(ctx, bg, sess, fmt.Sprintf("a%s%04x", prefix, i))
			})
		}
		reqWG.Wait()
	})
	for i, sess := range companionSessions {
		bg.companionWG.Go(func() {
			b.runCompanionSession(ctx, bg, sess, fmt.Sprintf("b%s%02x%08x", prefix, i, time.Now().UnixNano()&0xffffffff), compactAgent)
		})
	}
}

func (b *bench) runLongCompactLoadItem(ctx context.Context, bg *longCompactBgState, sess db.Session, id string) {
	tr := newTrial(task(id, longCompactLoadFault, 1))
	tr.release()
	b.sim.active.Store(sess.UUID, tr)
	b.sim.active.Store(id, tr)
	defer b.sim.active.Delete(sess.UUID)
	defer b.sim.active.Delete(id)
	receipt, err := b.submit(ctx, "/v1/sessions/"+sess.ExternalID, tr.Inputs[0])
	if err != nil {
		bg.missed.Add(1)
		bg.recordErr(err)
		return
	}
	if err = b.verify(ctx, tr, sess, []string{receipt}); err != nil {
		bg.missed.Add(1)
		bg.recordErr(err)
		return
	}
	bg.verified.Add(1)
}

func (b *bench) runCompanionSession(ctx context.Context, bg *longCompactBgState, sess db.Session, id, _ string) {
	p := longCompactTask(id, longCompactCompanionFault, longCompactCompanionTurns)
	tr := newTrial(p)
	tr.longCompact = newLongCompactState()
	tr.release()
	b.sim.active.Store(sess.UUID, tr)
	b.sim.active.Store(id, tr)
	defer b.sim.active.Delete(sess.UUID)
	defer b.sim.active.Delete(id)
	path := "/v1/sessions/" + sess.ExternalID
	ids := make([]string, 0, p.Turns)
	for i, input := range p.Inputs {
		eid, err := b.submit(ctx, path, input)
		if err != nil {
			bg.recordErr(fmt.Errorf("companion %s turn %d: %w", id, i+1, err))
			return
		}
		ids = append(ids, eid)
		ev, err := b.database.GetSessionEvent(ctx, b.workspace, sess.ExternalID, eid)
		if err != nil {
			bg.recordErr(err)
			return
		}
		if err = b.waitSingleTurn(ctx, tr, ev.UUID); err != nil {
			bg.recordErr(fmt.Errorf("companion %s turn %d wait: %w", id, i+1, err))
			return
		}
	}
	if err := b.verify(ctx, tr, sess, ids); err != nil {
		bg.recordErr(err)
		return
	}
	checkpoints, err := b.auditCheckpoints(ctx, sess, tr.longCompact, p)
	if err != nil || len(checkpoints) < 2 {
		bg.recordErr(errors.Join(err, fmt.Errorf("companion %s compactions=%d", id, len(checkpoints))))
		return
	}
	bg.compVerified.Add(1)
	bg.compMu.Lock()
	bg.compCounts = append(bg.compCounts, len(checkpoints))
	bg.compMu.Unlock()
}

func (b *bench) waitSingleTurn(ctx context.Context, tr *trial, turnUUID string) error {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case e := <-tr.events:
			if e.Lease.Ref.UUID == turnUUID && (e.Point == "F07" || (e.Point == "direct-end" && e.SettledState == "completed")) {
				return nil
			}
		}
	}
}

func (b *bench) auditCheckpoints(ctx context.Context, sess db.Session, lc *longCompactState, p plan) ([]cloudharness.CompactionSummary, error) {
	ref := db.HarnessTurnRef{
		OrganizationUUID: sess.OrganizationUUID,
		WorkspaceUUID:    sess.WorkspaceUUID,
		SessionUUID:      sess.UUID,
		ThreadUUID:       sess.UUID,
	}
	store := b.database.HarnessConversation(db.HarnessTurnLease{Ref: ref})
	id := cloudharness.ThreadID(sess.UUID)
	lc.mu.Lock()
	summaries := maps.Clone(lc.summaries)
	lc.mu.Unlock()
	var reversed []cloudharness.CompactionSummary
	var before *int64
	for {
		sum, err := store.LoadLatestCompactionSummaryUpTo(ctx, id, before)
		if err != nil {
			return nil, err
		}
		if sum == nil {
			break
		}
		reversed = append(reversed, *sum)
		prev := sum.UpToOrder - 1
		before = &prev
	}
	slices.Reverse(reversed)
	for i, sum := range reversed {
		round := i + 1
		want := compaction.FrameSummary(summaries[round])
		if summaries[round] == "" || sum.Summary != want {
			return nil, fmt.Errorf("checkpoint %d mismatch (upTo=%d)", round, sum.UpToOrder)
		}
		if i > 0 && sum.UpToOrder <= reversed[i-1].UpToOrder {
			return nil, fmt.Errorf("non-increasing checkpoint order at %d", round)
		}
	}
	history, at, err := store.LoadHistory(ctx, id)
	if err != nil || at == nil || len(reversed) == 0 || *at != reversed[len(reversed)-1].UpToOrder {
		return nil, errors.Join(err, errors.New("load history checkpoint mismatch"))
	}
	if len(history) == 0 || history[len(history)-1] == nil {
		return nil, errors.New("empty restored history")
	}
	if last, ok := history[len(history)-1].(cloudharness.AssistantMessage); !ok || last.TextContent("") != p.Expected[len(p.Expected)-1] {
		return nil, errors.New("latest assistant message mismatch in restored history")
	}
	return reversed, nil
}

func (b *bench) auditLongCompactSSE(ctx context.Context, path, cursor string, wantReplies []string) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	feed, err := b.openFeed(ctx, path, cursor)
	if err != nil {
		return err
	}
	n, compacted := 0, 0
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("long-compact SSE timeout (replayed=%d/%d compacted=%d): %w", n, len(wantReplies), compacted, ctx.Err())
		case frame, ok := <-feed.frames:
			if !ok || frame.err != nil {
				return errors.Join(errors.New("long-compact SSE disconnected"), frame.err)
			}
			if err := feed.record(frame.e); err != nil {
				return err
			}
			switch frame.e.Type {
			case "agent.thread_context_compacted":
				compacted++
			case "agent.message":
				if n >= len(wantReplies) || len(frame.e.Content) != 1 || frame.e.Content[0].Text != wantReplies[n] {
					return fmt.Errorf("long-compact SSE reply mismatch at %d", n)
				}
				n++
			case "session.status_idle":
				if n == len(wantReplies) && compacted >= 2 {
					return nil
				}
			}
		}
	}
}

func (b *bench) auditLongCompaction(ctx context.Context, r *longCompactRunner) error {
	if err := b.verify(ctx, r.mainTrial, r.mainSess, r.turnIDs); err != nil {
		return err
	}
	thread, ok, err := b.database.GetPrimarySessionThreadExternalID(ctx, b.workspace, r.mainSess.ExternalID)
	if err != nil || !ok {
		return errors.Join(err, errors.New("missing primary thread"))
	}
	sessEvents, sessPages, err := b.eventHistoryWithPages(ctx, r.mainPath)
	if err != nil {
		return err
	}
	threadEvents, threadPages, err := b.eventHistoryWithPages(ctx, r.mainPath+"/threads/"+thread)
	if err != nil {
		return err
	}
	checkpoints, err := b.auditCheckpoints(ctx, r.mainSess, r.lc, r.mainTrial.plan)
	if err != nil {
		return err
	}
	sIDs := compactIDs(sessEvents)
	tIDs := compactIDs(threadEvents)
	if !distinctCompactIDs(sIDs, len(checkpoints)) || !slices.Equal(sIDs, tIDs) {
		return fmt.Errorf("compaction events mismatch: session=%d thread=%d db=%d", len(sIDs), len(tIDs), len(checkpoints))
	}
	if err := b.auditLongCompactSSE(ctx, r.mainPath, r.turnIDs[longCompactSSEAnchorTurn-1], r.mainTrial.Expected[longCompactSSEAnchorTurn-1:]); err != nil {
		return err
	}
	r.lc.mu.Lock()
	r.proof.MaxMessagesToLLM = r.lc.maxMsgs
	r.lc.mu.Unlock()
	r.proof.TurnsCompleted = len(r.turnIDs)
	r.proof.Compactions = len(checkpoints)
	r.proof.ProactiveCompactions = len(checkpoints) - r.proof.ReactiveCompactions
	r.proof.SummaryRequests = int(r.lc.summaryReqs.Load())
	r.proof.DistinctWorkers = len(r.workersSeen)
	r.proof.SessionEventPages = sessPages
	r.proof.ThreadEventPages = threadPages
	r.proof.SSEReplayVerified = true
	return nil
}

func (b *bench) prepareLongCompactSessions(ctx context.Context, compactAgent string, loadTotal int) (db.Session, []db.Session, []db.Session, error) {
	mainSess, err := b.session(ctx, compactAgent, "")
	if err != nil {
		return db.Session{}, nil, nil, err
	}
	loadSessions := make([]db.Session, loadTotal)
	companionSessions := make([]db.Session, longCompactCompanionCount)
	var setup errgroup.Group
	setup.SetLimit(8)
	for i := range loadSessions {
		setup.Go(func() error {
			sess, e := b.session(ctx, b.agent, "")
			loadSessions[i] = sess
			return e
		})
	}
	for i := range companionSessions {
		setup.Go(func() error {
			sess, e := b.session(ctx, compactAgent, "")
			companionSessions[i] = sess
			return e
		})
	}
	if err := setup.Wait(); err != nil {
		return db.Session{}, nil, nil, err
	}
	return mainSess, loadSessions, companionSessions, nil
}

func (b *bench) runLongCompaction(ctx context.Context, s *suite) error {
	p := s.Tasks[0]
	proof := &longCompactProof{
		LoadRate:  s.Rate,
		LoadTotal: s.Rate * longCompactLoadSeconds,
	}
	compactAgent, err := b.createCompactAgent(ctx)
	if err != nil {
		return err
	}
	mainSess, loadSessions, companionSessions, err := b.prepareLongCompactSessions(ctx, compactAgent, proof.LoadTotal)
	if err != nil {
		return err
	}
	mainPlan := longCompactTask(p.ID, longCompactionProfile, longCompactTurns)
	mainTrial := newTrial(mainPlan)
	lc := newLongCompactState()
	mainTrial.longCompact = lc
	defer lc.releaseAll()
	b.sim.active.Store(mainSess.UUID, mainTrial)
	b.sim.active.Store(mainPlan.ID, mainTrial)
	defer b.sim.active.Delete(mainSess.UUID)
	defer b.sim.active.Delete(mainPlan.ID)

	bg := &longCompactBgState{}
	b.startLongCompactBackground(ctx, bg, loadSessions, companionSessions, compactAgent, s.Rate, p.ID[:min(2, len(p.ID))])

	runner := &longCompactRunner{
		bench:       b,
		mainSess:    mainSess,
		mainPath:    "/v1/sessions/" + mainSess.ExternalID,
		mainTrial:   mainTrial,
		lc:          lc,
		proof:       proof,
		workersSeen: map[string]bool{},
	}
	phaseErr := runner.runPhases1To3(ctx)
	if phaseErr == nil {
		phaseErr = runner.runPhase4MidCrash(ctx)
	}
	if phaseErr == nil {
		phaseErr = runner.runPhase5PostCommitCrash(ctx)
	}
	if phaseErr == nil {
		phaseErr = runner.runPhases6To7(ctx)
	}
	bg.loadWG.Wait()
	bg.companionWG.Wait()
	if phaseErr == nil {
		if err := b.canary(ctx, mainTrial, 1); err != nil {
			phaseErr = fmt.Errorf("after-recovery canary: %w", err)
		} else {
			proof.AfterCanaryMS = mainTrial.canaries[1]
		}
	}
	drainErr := b.drain(ctx)
	if phaseErr == nil {
		phaseErr = b.auditLongCompaction(ctx, runner)
	}
	sampleErr := b.sample(ctx, s, p.ID)
	proof.CompanionVerified = int(bg.compVerified.Load())
	bg.compMu.Lock()
	proof.CompanionCompactions = slices.Clone(bg.compCounts)
	bg.compMu.Unlock()
	proof.LoadVerified = int(bg.verified.Load())
	proof.LoadMissed = int(bg.missed.Load())
	bg.errMu.Lock()
	bgErr := bg.err
	bg.errMu.Unlock()
	runErr := errors.Join(phaseErr, bgErr, drainErr, sampleErr)
	r := outcome{
		ID:             p.ID,
		Fault:          longCompactionProfile,
		LongCompaction: proof,
		CanaryMS:       mainTrial.canaries,
		Hit:            runErr == nil && proof.valid(),
		DurationMS:     time.Since(mainTrial.started).Milliseconds(),
	}
	if runErr != nil {
		r.Failure = runErr.Error()
	}
	s.Results = append(s.Results, r)
	return runErr
}

func (s *suite) checkLongCompaction() error {
	if len(s.Tasks) != 1 || len(s.Results) != 1 {
		return errors.New("incomplete long-compaction suite")
	}
	r := s.Results[0]
	if r.Fault != longCompactionProfile || !r.LongCompaction.valid() || len(r.CanaryMS) != 2 {
		return errors.New("missing long-compaction proof")
	}
	return nil
}

func (s *suite) longCompactionReport() string {
	if s.Profile != longCompactionProfile || len(s.Results) == 0 || s.Results[0].LongCompaction == nil {
		return ""
	}
	p := s.Results[0].LongCompaction
	return fmt.Sprintf("\n### Long session multi-compaction & cross-worker recovery\n\n- Primary session: turns=%d compactions=%d (proactive=%d reactive=%d) summary_requests=%d max_msgs_to_llm=%d distinct_workers=%d\n- Cache switches: cold=%s (%t) stale_L1_syncs=+%d stale_L2_existed=%t stale_L2_syncs=+%d\n- Crashes & handoffs: mid_compact=%d->%d(epoch=%d, %dms) post_commit=%d->%d(epoch=%d, %dms, dup=%d) graceful=%d->%d(%dms)\n- Pages & SSE: session_pages=%d thread_pages=%d sse_replay=%t · Companion (%d): compactions=%v\n- Concurrent %d RPS load: %d/%d verified (%d missed) · Canary=[%d %d] ms\n",
		p.TurnsCompleted, p.Compactions, p.ProactiveCompactions, p.ReactiveCompactions, p.SummaryRequests, p.MaxMessagesToLLM, p.DistinctWorkers,
		p.ColdSwitchWorker, p.ColdSwitchDone, p.StaleL1SyncDelta, p.StaleL2FileExisted, p.StaleL2SyncDelta,
		p.MidCompactDeadPID, p.MidCompactNewPID, p.MidCompactEpoch, p.MidCompactTakeoverMS,
		p.PostCommitDeadPID, p.PostCommitNewPID, p.PostCommitEpoch, p.PostCommitTakeoverMS, p.PostCommitDuplicateSummaries,
		p.GracefulOldPID, p.GracefulNewPID, p.GracefulTakeoverMS,
		p.SessionEventPages, p.ThreadEventPages, p.SSEReplayVerified, p.CompanionVerified, p.CompanionCompactions,
		p.LoadRate, p.LoadVerified, p.LoadTotal, p.LoadMissed, p.DuringCanaryMS, p.AfterCanaryMS)
}
