package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/probe"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/compaction"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

const (
	compactCommit = "compact-commit"
	compactCrash  = "compact-crash"
	compactReply  = "compact-reply"
	compactQueue  = "compact-queue"
	compactPrefix = 6
)

var compactCases = []string{compactReply, compactQueue, compactCrash}

func (p plan) compactCase() bool {
	return p.Fault == compactCommit || slices.Contains(compactCases, p.Fault)
}

func compactTask(id, fault string) plan {
	p := task(id, fault, compactPrefix+2)
	for i := range compactPrefix {
		p.Expected[i] += strings.Repeat(fmt.Sprintf("-history%02d", i), 180)
	}
	return p
}

type compactProof struct {
	Prefix, Through              int64
	Prior                        []int64 `json:"prior,omitempty"`
	Digest                       string
	Requests, Saves, Resumed     int32
	Events                       []int
	Queued, ReplyLost, TakenOver bool
	CommittedEvents              []string
	Stream                       *sseEvidence `json:"sse,omitempty"`
	watch                        *sseWatch
	CommittedBeforeKill          bool
	WriteUUID                    string
	scope                        db.SandboxToolCallScope
	dir                          string
}

func (b *bench) runCompact(ctx context.Context, s *suite) error {
	if err := b.runSerialFaults(ctx, s); err != nil {
		return err
	}
	for i, r := range s.Results {
		if err := b.auditCompact(ctx, s.Tasks[i], r.Compact); err != nil {
			return err
		}
	}
	return nil
}

func (b *bench) compactSession(ctx context.Context, t *trial, s db.Session) (outcome, error) {
	p := &compactProof{}
	t.compact = p
	r := outcome{Compact: p}
	path := "/v1/sessions/" + s.ExternalID
	c, err := b.sandboxFixture(ctx, s)
	if err != nil {
		return r, err
	}
	var ids []string
	submit := func(i int) error {
		id, err := b.submit(ctx, path, t.Inputs[i])
		if err == nil {
			ids = append(ids, id)
		}
		return err
	}
	prior, err := b.prepareCompact(ctx, t, c, submit)
	if err != nil {
		return r, err
	}
	if b.withPeer {
		p.watch, err = b.watchSession(ctx, path)
		if err != nil {
			return r, err
		}
		p.Stream = &p.watch.proof
	}
	final := boundary(t.rounds())
	if err = submit(final); err != nil {
		return r, err
	}
	if p.watch != nil {
		if err = p.watch.detach(ctx); err != nil {
			return r, err
		}
	}
	owner, err := t.wait(ctx, "claim", 15*time.Second)
	if err != nil {
		return r, err
	}
	if err = b.checkCompactBarrier(ctx, t, owner, prior, path); err != nil {
		return r, err
	}
	if t.Fault == compactQueue {
		if err = submit(final + 1); err != nil {
			return r, err
		}
		if err = b.confirmQueuedInput(ctx, s.ExternalID, ids[final+1], owner); err != nil {
			return r, err
		}
		p.Queued = true
	}
	at, err := b.interruptCompact(ctx, t, owner)
	if err != nil {
		return r, err
	}
	r.Hit = true
	t.confirm(at)
	if _, err = t.wait(ctx, "F07", 30*time.Second); err != nil {
		return r, err
	}
	if p.watch != nil {
		if err = p.watch.resume(ctx, b); err != nil {
			return r, err
		}
	}
	if !p.Queued {
		if err = submit(final + 1); err != nil {
			return r, err
		}
	}
	if err = b.verify(ctx, t, s, ids); err != nil {
		return r, err
	}
	r.RecoveryMS = time.Since(at).Milliseconds()
	if p.watch != nil {
		if err = p.watch.verify(ctx, b); err != nil {
			return r, err
		}
	}
	wm, err := b.readWatermark(ctx, t, owner)
	if err != nil {
		return r, err
	}
	p.Through, p.Digest = wm.LatestSummaryAt, wm.LatestSummaryDigest
	p.Requests, p.Saves, p.Resumed = t.attempts.Load(), t.compactSaved.Load(), t.resumed.Load()
	return r, b.auditCompact(ctx, t.plan, p)
}

func (p *compactProof) seedWrite(ctx context.Context, b *bench, t plan, c sandboxClient) error {
	if err := c.start(ctx, t); err != nil {
		return err
	}
	p.scope, p.WriteUUID = c.scope, c.call.UUID
	dir, err := os.MkdirTemp(b.dir, "compact-")
	if err != nil {
		return err
	}
	p.dir = dir
	if err = applySandboxEffect(ctx, t, dir); err != nil {
		return err
	}
	return c.batchResult(ctx, "applied-"+t.ID)
}

func (b *bench) interruptCompact(ctx context.Context, t *trial, owner probe.Event) (time.Time, error) {
	at := time.Now()
	if t.Fault == compactCrash || t.Fault == compactCommit {
		worker := b.children[owner.PID]
		if worker == nil || !strings.HasPrefix(worker.name, "w") {
			return at, errors.New("missing summary owner")
		}
		if err := worker.stop(); err != nil {
			return at, err
		}
		at = time.Now()
		delete(b.children, owner.PID)
		if t.compact.watch != nil {
			if err := t.compact.watch.failover(ctx, b, at, t.compact.CommittedEvents); err != nil {
				return at, err
			}
		}
		t.release()
		_, err := t.redelivery(ctx, owner, "claim")
		t.compact.TakenOver = err == nil
		if err = errors.Join(err, b.start(ctx, worker.name)); err != nil {
			return at, err
		}
	} else {
		t.release()
		if t.Fault == compactReply {
			lost, err := t.wait(ctx, "compact-reply-lost", 15*time.Second)
			if err != nil || lost.PID != owner.PID || lost.Lease != owner.Lease {
				return at, errors.Join(err, errors.New("wrong summary reply"))
			}
			at = lost.At
			t.compact.ReplyLost = true
		}
	}
	b.sim.log.add("faults", t.ID, owner)
	return at, nil
}

func (b *bench) auditCompact(ctx context.Context, t plan, p *compactProof) error {
	if err := readEffect(p.dir, t); err != nil {
		return err
	}
	row, err := b.database.GetSandboxToolCall(ctx, p.scope)
	if err != nil || row.State != "succeeded" || row.Attempt != 1 || row.UUID != p.WriteUUID {
		return errors.Join(err, errors.New("write replay or replacement"))
	}
	ref := db.HarnessTurnRef{OrganizationUUID: p.scope.OrganizationUUID, WorkspaceUUID: p.scope.WorkspaceUUID}
	code, found, err := b.database.GetCodeSession(ctx, p.scope.CodeSessionID)
	if err != nil || !found {
		return errors.Join(err, errors.New("missing code session"))
	}
	if t.Fault == compactCommit {
		events, e := b.eventHistory(ctx, "/v1/sessions/"+code.SessionExternalID)
		if e != nil || !slices.Equal(compactIDs(events), p.CommittedEvents) {
			return errors.Join(e, errors.New("committed events changed after takeover"))
		}
	}
	ref.SessionUUID, ref.ThreadUUID = code.SessionUUID, code.SessionUUID
	store := b.database.HarnessConversation(db.HarnessTurnLease{Ref: ref})
	id := cloudharness.ThreadID(ref.SessionUUID)
	summary, err := store.LoadLatestCompactionSummaryUpTo(ctx, id, nil)
	if err != nil || summary == nil || summary.UpToOrder != p.Prefix || summary.Summary != compaction.FrameSummary(t.roundSummary(t.rounds())) {
		return errors.Join(err, fmt.Errorf("unexpected checkpoint at %d/%d", p.Through, p.Prefix))
	}
	if err = p.auditPrior(ctx, t, store, id); err != nil {
		return err
	}
	history, at, err := store.LoadHistory(ctx, id)
	if err != nil || at == nil || *at != p.Prefix {
		return errors.Join(err, errors.New("invalid restored prefix"))
	}
	var texts []string
	for _, msg := range history {
		switch v := msg.(type) {
		case cloudharness.UserMessage:
			if v.Source == nil || v.Source.Kind == cloudharness.MessageSourceCompactionCheckpoint {
				text := v.Text
				if text == "" && len(v.Blocks) == 1 {
					text = v.Blocks[0].Text
				}
				texts = append(texts, text)
			}
		case cloudharness.RequestHeader:
			continue
		case cloudharness.AssistantMessage:
			texts = append(texts, v.TextContent(""))
		default:
			return fmt.Errorf("unpaired restored message %T", msg)
		}
	}
	final := boundary(t.rounds())
	if !slices.Equal(texts, []string{summary.Summary, t.Inputs[final], t.Expected[final], t.Inputs[final+1], t.Expected[final+1]}) {
		return fmt.Errorf("unexpected restored history %.450q", texts)
	}
	return nil
}

func (b *bench) prepareCompact(ctx context.Context, t *trial, c sandboxClient, submit func(int) error) (db.HarnessThreadWatermark, error) {
	p := t.compact
	var empty db.HarnessThreadWatermark
	var err error
	var last probe.Event
	for i := range compactPrefix {
		if err = submit(i); err != nil {
			return empty, err
		}
		if i == 0 {
			if err = p.seedWrite(ctx, b, t.plan, c); err != nil {
				return empty, err
			}
		}
		last, err = t.wait(ctx, "F07", 20*time.Second)
		if err != nil {
			return empty, fmt.Errorf("warmup %d: %w", i, err)
		}
	}
	prior, err := b.readWatermark(ctx, t, last)
	if err != nil || !prior.Exists || prior.MessageCount < 2*compactPrefix || prior.LatestSummaryAt != 0 {
		return empty, errors.Join(err, errors.New("invalid history prefix"))
	}
	p.Prefix = prior.MessageCount
	for j := 1; j < t.rounds(); j++ {
		p.Prior = append(p.Prior, p.Prefix)
		for i := boundary(j); i < boundary(j+1); i++ {
			if err = submit(i); err != nil {
				return empty, err
			}
			last, err = t.wait(ctx, "F07", 20*time.Second)
			if err != nil {
				return empty, fmt.Errorf("round %d turn %d: %w", j, i, err)
			}
		}
		wm, e := b.readWatermark(ctx, t, last)
		if e != nil || wm.LatestSummaryAt != p.Prefix || wm.LatestSummaryDigest != t.digest(j) || wm.MessageCount <= p.Prefix || t.compactSaved.Load() != int32(j) {
			return empty, errors.Join(e, fmt.Errorf("unexpected round %d watermark %+v", j, wm))
		}
		prior = wm
		p.Prefix = wm.MessageCount
	}
	return prior, nil
}

func (p *compactProof) auditPrior(ctx context.Context, t plan, store *db.HarnessConversationStore, id cloudharness.ThreadID) error {
	before := p.Prefix - 1
	for i := len(p.Prior) - 1; i >= 0; i-- {
		older, e := store.LoadLatestCompactionSummaryUpTo(ctx, id, &before)
		if e != nil || older == nil || older.UpToOrder != p.Prior[i] || older.Summary != compaction.FrameSummary(t.roundSummary(i+1)) {
			return errors.Join(e, fmt.Errorf("missing or changed summary %d", i+1))
		}
		before = older.UpToOrder - 1
	}
	older, err := store.LoadLatestCompactionSummaryUpTo(ctx, id, &before)
	if err != nil || older != nil {
		return errors.Join(err, errors.New("unexpected prior checkpoint"))
	}
	return nil
}

func (s *suite) chainProfile() bool {
	return s.Profile == "compact-chain" || s.Profile == compactCommit || s.Profile == sseProfile
}

func (b *bench) checkCompactBarrier(ctx context.Context, t *trial, owner probe.Event, prior db.HarnessThreadWatermark, path string) error {
	if t.Fault == compactCommit {
		hit, err := t.wait(ctx, "compact-saved", 20*time.Second)
		if err != nil || hit.PID != owner.PID || hit.Lease != owner.Lease {
			return errors.Join(err, errors.New("invalid summary owner"))
		}
		wm, err := b.readWatermark(ctx, t, owner)
		if err != nil || !wm.Exists || wm.LatestSummaryAt != prior.MessageCount || wm.LatestSummaryDigest != t.digest(t.rounds()) {
			return errors.Join(err, errors.New("missing committed checkpoint"))
		}
		events, err := b.eventHistory(ctx, path)
		if err != nil {
			return err
		}
		t.compact.CommittedEvents = compactIDs(events)
		if !distinctCompactIDs(t.compact.CommittedEvents, t.rounds()) {
			return errors.New("missing committed compaction event before kill")
		}
		t.compact.CommittedBeforeKill = true
		return nil
	}
	if _, err := t.wait(ctx, "summary", 20*time.Second); err != nil {
		return err
	}
	before, err := b.readWatermark(ctx, t, owner)
	if err != nil || !before.Exists || before.LatestSummaryAt != prior.LatestSummaryAt || before.LatestSummaryDigest != prior.LatestSummaryDigest {
		return errors.Join(err, errors.New("summary changed before fault"))
	}

	return nil
}

func (b *bench) confirmQueuedInput(ctx context.Context, sessionID, id string, owner probe.Event) error {
	pending, err := b.database.GetSessionEvent(ctx, b.workspace, sessionID, id)
	if err != nil {
		return err
	}
	ref := owner.Lease.Ref
	ref.UUID = pending.UUID
	queued, found, err := b.database.FindHarnessTurn(ctx, ref)
	if err != nil || !found || queued.State != "queued" {
		return errors.Join(err, errors.New("new input not pending"))
	}
	return nil
}
