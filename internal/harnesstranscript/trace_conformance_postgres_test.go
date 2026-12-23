//go:build integration

package harnesstranscript

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/open-managed-agents/internal/testutil/harnesstrace"
)

type tsSegProjection struct {
	Expired bool   `json:"expired"`
	From    int    `json:"from"`
	Object  string `json:"object"`
	State   string `json:"state"`
	To      int    `json:"to"`
	Token   int    `json:"token"`
}

type tsWorkerProjection struct {
	Phase string `json:"phase"`
	Seg   int    `json:"seg"`
	Token int    `json:"token"`
}

type tsPrunerProjection struct {
	From  int    `json:"from"`
	Phase string `json:"phase"`
	To    int    `json:"to"`
}

type tsExporterProjection struct {
	Phase  string `json:"phase"`
	Rows   []int  `json:"rows"`
	Sealed int    `json:"sealed"`
	Segs   []int  `json:"segs"`
	Tail   int    `json:"tail"`
}

type tsStateProjection struct {
	Aborts         int                           `json:"aborts"`
	Active         bool                          `json:"active"`
	Compacted      int                           `json:"compacted"`
	Deleted        bool                          `json:"deleted"`
	Discarded      []int                         `json:"discarded"`
	Exporter       tsExporterProjection          `json:"exporter"`
	Exports        int                           `json:"exports"`
	Faults         int                           `json:"faults"`
	LastExport     []int                         `json:"lastExport"`
	LastExportTail int                           `json:"lastExportTail"`
	Latest         int                           `json:"latest"`
	NextSeg        int                           `json:"nextSeg"`
	NextToken      int                           `json:"nextToken"`
	Orphans        int                           `json:"orphans"`
	Pruned         int                           `json:"pruned"`
	PrunedLatest   int                           `json:"prunedLatest"`
	Pruner         tsPrunerProjection            `json:"pruner"`
	Sealed         int                           `json:"sealed"`
	Segs           map[string]tsSegProjection    `json:"segs"`
	SlowExpiries   int                           `json:"slowExpiries"`
	Tail           int                           `json:"tail"`
	TurnStart      int                           `json:"turnStart"`
	Turns          int                           `json:"turns"`
	Visible        []int                         `json:"visible"`
	Workers        map[string]tsWorkerProjection `json:"workers"`
}

type tsWorkerState struct {
	phase   string
	segID   int
	tokenID int
	token   string
	seg     db.HarnessTranscriptSegment
	entries []db.HarnessTranscriptEntry
	encoded EncodedSegment
}

type tsExportState struct {
	phase    string
	snapshot db.HarnessTranscriptSnapshot
	tailRows []db.HarnessTranscriptEntry
	sealedM  int
	tailM    int
	segIDs   []int
	rowSeqs  []int
}

type tsSegMeta struct {
	uuid        string
	objectKey   string
	fromModel   int
	toModel     int
	expectation Expectation
	abandoned   bool
	gcDeleted   bool
}

type transcriptSegmentsReplay struct {
	t                 *testing.T
	ctx               context.Context
	database          *db.DB
	pool              *pgxpool.Pool
	objects           *fakeSegmentStore
	svc               *Service
	baseTime          time.Time
	orgUUID           string
	wsUUID            string
	sessionUUID       string
	sessionExternalID string
	threadUUID        string
	claim             db.HarnessTurnClaim
	turns             int
	turnStart         int
	modelTail         int
	nextSeg           int
	nextToken         int
	faults            int
	slowExpiries      int
	aborts            int
	exports           int
	lastExport        []int
	lastExportTail    int
	modelToMaxPG      map[int]int64
	pgToModel         map[int64]int
	tsToModel         map[int64]int
	discardedSeqs     map[int]bool
	segMeta           map[int]*tsSegMeta
	uuidToSegID       map[string]int
	tokenToID         map[string]int
	workers           map[int]*tsWorkerState
	pruner            tsPrunerProjection
	pruneFromPG       int64
	pruneToPG         int64
	exporter          tsExportState
	deletedCache      bool
}

func TestHarnessTraceTranscriptSegments(t *testing.T) {
	harnesstrace.Run(t, "transcriptSegments", func(t *testing.T, source, data []byte) error {
		r := &transcriptSegmentsReplay{t: t}
		return harnesstrace.Replay("transcriptSegments", source, data, r.apply, r.observe)
	})
}

func (r *transcriptSegmentsReplay) apply(cmd harnesstrace.Command) error {
	if cmd.Op == "init" {
		return r.applyInit()
	}
	if err := r.applyTurnOp(cmd); err != errTSUnhandled {
		return err
	}
	if err := r.applySealOp(cmd); err != errTSUnhandled {
		return err
	}
	if err := r.applyPruneOp(cmd); err != errTSUnhandled {
		return err
	}
	if err := r.applyExportOrLifecycleOp(cmd); err != errTSUnhandled {
		return err
	}
	return fmt.Errorf("unknown transcriptSegments op %s", cmd.Op)
}

var errTSUnhandled = errors.New("unhandled op")

func (r *transcriptSegmentsReplay) applyInit() error {
	r.ctx, r.database, r.pool, _ = openIsolatedServiceDB(r.t)
	r.objects = &fakeSegmentStore{bucket: "oma-test", blobs: make(map[string][]byte)}
	r.baseTime = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	policy := testPolicy()
	policy.TargetSegmentEntries = 1000
	policy.OwnerTTL = 10 * time.Minute
	policy.PruneMinAge = 24 * time.Hour
	svc, err := New(r.database, r.objects, policy, slog.New(slog.DiscardHandler))
	if err != nil {
		return err
	}
	svc.now = func() time.Time { return time.Now().UTC().Add(8 * 24 * time.Hour) }
	r.svc = svc
	r.orgUUID = uuid.NewString()
	r.wsUUID = uuid.NewString()
	r.sessionUUID = uuid.NewString()
	r.threadUUID = r.sessionUUID
	r.sessionExternalID = "sesn_ht_trace_" + r.sessionUUID[:8]
	r.nextSeg = 1
	r.nextToken = 1
	r.lastExport = []int{}
	r.modelToMaxPG = map[int]int64{0: 0}
	r.pgToModel = map[int64]int{0: 0}
	r.tsToModel = make(map[int64]int)
	r.discardedSeqs = make(map[int]bool)
	r.segMeta = make(map[int]*tsSegMeta)
	r.uuidToSegID = make(map[string]int)
	r.tokenToID = make(map[string]int)
	r.workers = map[int]*tsWorkerState{1: {phase: "idle"}, 2: {phase: "idle"}}
	r.pruner = tsPrunerProjection{Phase: "idle"}
	r.exporter = tsExportState{phase: "idle", segIDs: []int{}, rowSeqs: []int{}}

	envUUID := uuid.NewString()
	if _, err := r.pool.Exec(r.ctx, `
		INSERT INTO sessions (
			uuid, external_id, organization_uuid, workspace_uuid, created_by_api_key_uuid,
			environment_uuid, environment_external_id, agent_uuid, agent_external_id,
			agent_version, agent_snapshot, status, execution_runtime
		) VALUES ($1, $2, $3, $4, $5, $6, 'env_ht_trace', $7, 'agent_ht_trace', 1, '{}', 'running', $8)`,
		r.sessionUUID, r.sessionExternalID, r.orgUUID, r.wsUUID, uuid.NewString(), envUUID, uuid.NewString(), sessioncontract.CloudHarnessRuntime,
	); err != nil {
		return err
	}
	if _, err := r.pool.Exec(r.ctx, `
		INSERT INTO code_sessions (
			external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id,
			environment_uuid, environment_external_id, metadata, current_worker_epoch, status
		) VALUES ($1, $2, $3, $4, $5, $6, 'env_ht_trace', jsonb_build_object('config', jsonb_build_object('worker_transport', $7::text)), 1, 'active')`,
		"cses_"+r.sessionUUID[:8], r.orgUUID, r.wsUUID, r.sessionUUID, r.sessionExternalID, envUUID, sessioncontract.CloudHarnessRuntime,
	); err != nil {
		return err
	}
	if _, err := r.pool.Exec(r.ctx, `
		INSERT INTO session_threads (
			external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, agent_snapshot, status
		) VALUES ($1, $2, $3, $4, $5, '{}', 'running')`,
		"sthr_ht_trace_"+r.sessionUUID[:8], r.orgUUID, r.wsUUID, r.sessionUUID, r.sessionExternalID,
	); err != nil {
		return err
	}
	conv := r.database.HarnessConversation(db.HarnessTurnLease{Ref: db.HarnessTurnRef{
		OrganizationUUID: r.orgUUID, WorkspaceUUID: r.wsUUID, SessionUUID: r.sessionUUID,
	}})
	return conv.EnsureRootThread(r.ctx, cloudharness.ThreadID(r.threadUUID))
}

func (r *transcriptSegmentsReplay) applyTurnOp(cmd harnesstrace.Command) error {
	switch cmd.Op {
	case "startTurn":
		return r.opStartTurn()
	case "appendMessage":
		return r.opAppendMessage()
	case "compact":
		cut, _ := strconv.Atoi(cmd.Args[0])
		pgCut := r.modelToMaxPG[cut]
		conv := r.database.HarnessConversation(db.HarnessTurnLease{Ref: db.HarnessTurnRef{
			OrganizationUUID: r.orgUUID, WorkspaceUUID: r.wsUUID, SessionUUID: r.sessionUUID,
		}})
		if err := conv.SaveCompactionSummary(r.ctx, cloudharness.ThreadID(r.threadUUID), fmt.Sprintf("summary-%d", cut), pgCut); err != nil {
			return err
		}
		var afterPG int64
		if err := r.pool.QueryRow(r.ctx, `SELECT tail_seq FROM harness_thread_hierarchy WHERE session_uuid = $1 AND thread_uuid = $1`, r.sessionUUID).Scan(&afterPG); err != nil {
			return err
		}
		r.pgToModel[afterPG] = r.modelTail
		return nil
	case "finishTurn":
		return r.opFinishTurn()
	case "discardTurn":
		return r.opDiscardTurn()
	default:
		return errTSUnhandled
	}
}

func (r *transcriptSegmentsReplay) opStartTurn() error {
	ref := db.HarnessTurnRef{
		UUID:             uuid.NewString(),
		OrganizationUUID: r.orgUUID,
		WorkspaceUUID:    r.wsUUID,
		SessionUUID:      r.sessionUUID,
		ThreadUUID:       r.threadUUID,
	}
	r.turns++
	if _, err := r.database.AppendSessionUserEvents(r.ctx, r.wsUUID, r.sessionExternalID, []db.SessionEvent{{
		UUID:       ref.UUID,
		ExternalID: fmt.Sprintf("sevt_ht_trace_%d", r.turns),
		EventType:  "user.message",
		CreatedAt:  r.baseTime,
		Payload:    json.RawMessage(`{"content":[{"type":"text","text":"step"}]}`),
	}}, nil, nil, nil); err != nil {
		return err
	}
	claim, err := r.database.ClaimHarnessTurn(r.ctx, ref, db.HarnessTurnDelivery{}, fmt.Sprintf("tok-%d", r.turns), time.Now().Add(time.Minute))
	if err != nil {
		return err
	}
	r.claim = claim
	r.turnStart = r.modelTail + 1
	return nil
}

func (r *transcriptSegmentsReplay) opAppendMessage() error {
	r.modelTail++
	k := r.modelTail
	conv := r.database.HarnessConversation(r.claim.Lease)
	err := conv.AppendMessages(r.ctx, cloudharness.ThreadID(r.threadUUID), []cloudharness.MessageWithID{{
		ID:      fmt.Sprintf("m%d", k),
		Message: cloudharness.UserMessage{Text: fmt.Sprintf("msg-%d", k)},
	}})
	if err != nil {
		return err
	}
	var pgSeq int64
	if err := r.pool.QueryRow(r.ctx, `SELECT tail_seq FROM harness_thread_hierarchy WHERE session_uuid = $1 AND thread_uuid = $1`, r.sessionUUID).Scan(&pgSeq); err != nil {
		return err
	}
	var createdAt time.Time
	if err := r.pool.QueryRow(r.ctx, `
		SELECT created_at FROM harness_conversation_history
		WHERE session_uuid = $1 AND thread_uuid = $1 AND entry_seq = $2`,
		r.sessionUUID, pgSeq,
	).Scan(&createdAt); err != nil {
		return err
	}
	r.tsToModel[createdAt.UTC().UnixNano()] = k
	var latestAt *time.Time
	if err := r.pool.QueryRow(r.ctx, `SELECT latest_message_at FROM harness_thread_hierarchy WHERE session_uuid = $1 AND thread_uuid = $1`, r.sessionUUID).Scan(&latestAt); err != nil {
		return err
	}
	if latestAt != nil {
		r.tsToModel[latestAt.UTC().UnixNano()] = k
	}
	r.modelToMaxPG[k] = pgSeq
	r.pgToModel[pgSeq] = k
	return nil
}

func (r *transcriptSegmentsReplay) opFinishTurn() error {
	if _, err := r.pool.Exec(r.ctx, `
		DELETE FROM harness_turns
		WHERE session_uuid = $1 AND thread_uuid = $1 AND turn_uuid = $2`,
		r.sessionUUID, r.claim.Lease.Ref.UUID,
	); err != nil {
		return err
	}
	if _, err := r.pool.Exec(r.ctx, `
		WITH updated AS (
			UPDATE harness_thread_state
			SET execution_state = 'completed'
			WHERE session_uuid = $1 AND thread_uuid = $1
			RETURNING session_uuid, thread_uuid
		), deleted_lease AS (
			DELETE FROM harness_thread_leases l
			USING updated u
			WHERE l.session_uuid = u.session_uuid AND l.thread_uuid = u.thread_uuid
		)
		UPDATE harness_thread_context
		SET version = version + 1
		WHERE session_uuid = $1 AND thread_uuid = $1`,
		r.sessionUUID,
	); err != nil {
		return err
	}
	r.turnStart = 0
	return nil
}

func (r *transcriptSegmentsReplay) opDiscardTurn() error {
	var beforePG int64
	if err := r.pool.QueryRow(r.ctx, `SELECT tail_seq FROM harness_thread_hierarchy WHERE session_uuid = $1 AND thread_uuid = $1`, r.sessionUUID).Scan(&beforePG); err != nil {
		return err
	}
	if _, err := r.database.RecordHarnessModelEvents(r.ctx, r.claim.Lease, r.claim.CodeSession, db.HarnessModelRejected, nil, nil); err != nil {
		return err
	}
	var afterPG int64
	if err := r.pool.QueryRow(r.ctx, `SELECT tail_seq FROM harness_thread_hierarchy WHERE session_uuid = $1 AND thread_uuid = $1`, r.sessionUUID).Scan(&afterPG); err != nil {
		return err
	}
	for p := beforePG + 1; p <= afterPG; p++ {
		r.pgToModel[p] = r.modelTail
	}
	if afterPG > r.modelToMaxPG[r.modelTail] {
		r.modelToMaxPG[r.modelTail] = afterPG
	}
	for m := r.turnStart; m <= r.modelTail; m++ {
		r.discardedSeqs[m] = true
	}
	var count int
	if err := r.pool.QueryRow(r.ctx, `
		SELECT count(*) FROM harness_conversation_history
		WHERE session_uuid = $1 AND thread_uuid = $1 AND entry_kind = 'turn_discarded' AND entry_seq > $2 AND entry_seq <= $3`,
		r.sessionUUID, beforePG, afterPG,
	).Scan(&count); err != nil || count != 1 {
		return fmt.Errorf("expected 1 turn_discarded entry, got count=%d err=%v", count, err)
	}
	r.turnStart = 0
	return nil
}

func (r *transcriptSegmentsReplay) applySealOp(cmd harnesstrace.Command) error {
	switch cmd.Op {
	case "register":
		w, _ := strconv.Atoi(cmd.Args[0])
		return r.opRegister(w)
	case "uploadOk":
		w, _ := strconv.Atoi(cmd.Args[0])
		return r.opUpload(w, false)
	case "uploadCorrupt":
		w, _ := strconv.Atoi(cmd.Args[0])
		return r.opUpload(w, true)
	case "verifyUpload":
		w, _ := strconv.Atoi(cmd.Args[0])
		return r.opVerifyUpload(w)
	case "attach":
		w, _ := strconv.Atoi(cmd.Args[0])
		return r.opAttach(w)
	case "crash":
		w, _ := strconv.Atoi(cmd.Args[0])
		r.workers[w] = &tsWorkerState{phase: "idle"}
		r.faults++
		return nil
	case "expireCrashed":
		id, _ := strconv.Atoi(cmd.Args[0])
		return r.opExpire(id, false)
	case "expireSlow":
		id, _ := strconv.Atoi(cmd.Args[0])
		return r.opExpire(id, true)
	case "takeOver":
		w, _ := strconv.Atoi(cmd.Args[0])
		id, _ := strconv.Atoi(cmd.Args[1])
		return r.opTakeOver(w, id)
	case "resume":
		w, _ := strconv.Atoi(cmd.Args[0])
		return r.opResume(w)
	default:
		return errTSUnhandled
	}
}

func (r *transcriptSegmentsReplay) opRegister(w int) error {
	thread, found, err := r.database.FindHarnessTranscriptThread(r.ctx, r.sessionUUID, r.threadUUID)
	if err != nil || !found {
		return fmt.Errorf("FindHarnessTranscriptThread: found=%t err=%v", found, err)
	}
	entries, err := r.svc.loadExactRange(r.ctx, r.sessionUUID, r.threadUUID, thread.SealedThroughSeq+1, thread.TailSeq)
	if err != nil {
		return err
	}
	encoded, err := Encode(entries)
	if err != nil {
		return err
	}
	segUUID := uuid.NewString()
	token := uuid.NewString()
	seg := db.HarnessTranscriptSegment{
		UUID:             segUUID,
		OrganizationUUID: thread.OrganizationUUID,
		WorkspaceUUID:    thread.WorkspaceUUID,
		SessionUUID:      thread.SessionUUID,
		ThreadUUID:       thread.ThreadUUID,
		FromSeq:          entries[0].Seq,
		ToSeq:            entries[len(entries)-1].Seq,
		EntryCount:       encoded.Count,
		Codec:            Codec,
		Bucket:           r.objects.Name(),
		ObjectKey:        ObjectKey(thread, segUUID),
		SizeBytes:        int64(len(encoded.Body)),
		RawBytes:         encoded.RawBytes,
		SHA256:           encoded.SHA256,
		OwnerToken:       &token,
	}
	if err := r.database.RegisterHarnessSegment(r.ctx, seg, r.svc.policy.OwnerTTL); err != nil {
		return err
	}
	segID := r.nextSeg
	r.nextSeg++
	tokenID := r.nextToken
	r.nextToken++
	r.segMeta[segID] = &tsSegMeta{
		uuid:      segUUID,
		objectKey: seg.ObjectKey,
		fromModel: r.pgToModel[thread.SealedThroughSeq] + 1,
		toModel:   r.pgToModel[seg.ToSeq],
		expectation: Expectation{
			Size: seg.SizeBytes, RawBytes: seg.RawBytes, SHA256: seg.SHA256,
			Count: seg.EntryCount, FromSeq: seg.FromSeq, ToSeq: seg.ToSeq,
		},
	}
	r.uuidToSegID[segUUID] = segID
	r.tokenToID[token] = tokenID
	r.workers[w] = &tsWorkerState{
		phase: "uploading", segID: segID, tokenID: tokenID, token: token,
		seg: seg, entries: entries, encoded: encoded,
	}
	return nil
}

func (r *transcriptSegmentsReplay) opUpload(w int, corrupt bool) error {
	wk := r.workers[w]
	if corrupt {
		r.faults++
		bad := []byte("corrupted-segment")
		r.objects.mu.Lock()
		r.objects.blobs[wk.seg.ObjectKey] = bad
		r.objects.mu.Unlock()
	} else {
		if err := r.svc.uploadSegment(r.ctx, wk.seg, wk.encoded.Body); err != nil {
			return err
		}
	}
	if r.deletedCache {
		r.workers[w] = &tsWorkerState{phase: "idle"}
		return nil
	}
	var state string
	var token *string
	err := r.pool.QueryRow(r.ctx, `SELECT state, owner_token FROM harness_transcript_segments WHERE uuid = $1`, wk.seg.UUID).Scan(&state, &token)
	if err == nil && state == "pending" && token != nil && *token == wk.token {
		wk.phase = "verifying"
		return nil
	}
	r.workers[w] = &tsWorkerState{phase: "idle"}
	return nil
}

func (r *transcriptSegmentsReplay) opVerifyUpload(w int) error {
	wk := r.workers[w]
	if r.deletedCache {
		r.workers[w] = &tsWorkerState{phase: "idle"}
		return nil
	}
	var state string
	var token *string
	if err := r.pool.QueryRow(r.ctx, `SELECT state, owner_token FROM harness_transcript_segments WHERE uuid = $1`, wk.seg.UUID).Scan(&state, &token); err != nil || state != "pending" || token == nil || *token != wk.token {
		r.workers[w] = &tsWorkerState{phase: "idle"}
		return nil
	}
	decoded, err := r.svc.readAndDecodeSegment(r.ctx, wk.seg)
	if err == nil && Equal(decoded, wk.entries) {
		wk.phase = "verified"
		return nil
	}
	if _, err := r.svc.abandonSegment(r.ctx, wk.seg, wk.token); err != nil {
		return err
	}
	r.segMeta[wk.segID].abandoned = true
	r.workers[w] = &tsWorkerState{phase: "idle"}
	return nil
}

func (r *transcriptSegmentsReplay) opAttach(w int) error {
	wk := r.workers[w]
	if _, err := r.svc.attachSegment(r.ctx, wk.seg, wk.token); err != nil {
		return err
	}
	r.workers[w] = &tsWorkerState{phase: "idle"}
	return nil
}

func (r *transcriptSegmentsReplay) opExpire(id int, slow bool) error {
	meta := r.segMeta[id]
	if _, err := r.pool.Exec(r.ctx, `
		UPDATE harness_transcript_segments
		SET owner_expires_at = NOW() - INTERVAL '1 minute'
		WHERE uuid = $1 AND state = 'pending'`, meta.uuid); err != nil {
		return err
	}
	if slow {
		r.slowExpiries++
	}
	return nil
}

func (r *transcriptSegmentsReplay) opTakeOver(w, id int) error {
	meta := r.segMeta[id]
	token := uuid.NewString()
	claimed, ok, err := r.database.TakeOverHarnessSegment(r.ctx, meta.uuid, token, r.svc.policy.OwnerTTL)
	if err != nil || !ok {
		return fmt.Errorf("TakeOverHarnessSegment: ok=%t err=%v", ok, err)
	}
	tokenID := r.nextToken
	r.nextToken++
	r.tokenToID[token] = tokenID
	r.workers[w] = &tsWorkerState{
		phase: "resuming", segID: id, tokenID: tokenID, token: token, seg: claimed,
	}
	return nil
}

func (r *transcriptSegmentsReplay) opResume(w int) error {
	wk := r.workers[w]
	if r.deletedCache {
		r.workers[w] = &tsWorkerState{phase: "idle"}
		return nil
	}
	decoded, abandon, err := r.svc.readSegmentForResume(r.ctx, wk.seg)
	if err != nil {
		return err
	}
	if !abandon {
		source, err := r.svc.loadExactRange(r.ctx, r.sessionUUID, r.threadUUID, wk.seg.FromSeq, wk.seg.ToSeq)
		if err != nil {
			return err
		}
		if Equal(decoded, source) {
			wk.phase = "verified"
			return nil
		}
	}
	if _, err := r.svc.abandonSegment(r.ctx, wk.seg, wk.token); err != nil {
		return err
	}
	r.segMeta[wk.segID].abandoned = true
	r.workers[w] = &tsWorkerState{phase: "idle"}
	return nil
}

func (r *transcriptSegmentsReplay) applyPruneOp(cmd harnesstrace.Command) error {
	switch cmd.Op {
	case "pruneBound":
		state, found, err := r.database.FindHarnessPruneState(r.ctx, r.sessionUUID, r.threadUUID)
		if err != nil || !found || !state.Idle {
			return fmt.Errorf("FindHarnessPruneState: found=%t state=%+v err=%v", found, state, err)
		}
		bound := min(state.SealedThroughSeq, state.CompactedThroughSeq)
		r.pruneFromPG = state.PrunedThroughSeq + 1
		r.pruneToPG = bound
		r.pruner = tsPrunerProjection{
			Phase: "bounded",
			From:  r.pgToModel[state.PrunedThroughSeq] + 1,
			To:    r.pgToModel[r.pruneToPG],
		}
		return nil
	case "pruneVerify":
		return r.opPruneVerify()
	case "pruneCommit":
		err := r.database.PruneHarnessEntries(r.ctx, r.sessionUUID, r.threadUUID, r.pruneFromPG, r.pruneToPG)
		if err != nil && !errors.Is(err, db.ErrHarnessPruneBlocked) && !errors.Is(err, db.ErrNotFound) {
			return err
		}
		r.pruner = tsPrunerProjection{Phase: "idle"}
		return nil
	case "pruneAbort":
		r.pruner = tsPrunerProjection{Phase: "idle"}
		r.aborts++
		return nil
	default:
		return errTSUnhandled
	}
}

func (r *transcriptSegmentsReplay) opPruneVerify() error {
	state, found, err := r.database.FindHarnessPruneState(r.ctx, r.sessionUUID, r.threadUUID)
	if err != nil || !found || !state.Idle || r.pruneFromPG != state.PrunedThroughSeq+1 || r.pruneToPG > min(state.SealedThroughSeq, state.CompactedThroughSeq) {
		r.pruner = tsPrunerProjection{Phase: "idle"}
		return nil
	}
	segments, err := r.database.ListAttachedHarnessSegmentsOverlapping(r.ctx, r.sessionUUID, r.threadUUID, r.pruneFromPG, r.pruneToPG)
	if err != nil {
		return err
	}
	expected := r.pruneFromPG
	for _, seg := range segments {
		if expected > r.pruneToPG {
			break
		}
		if seg.FromSeq > expected || seg.ToSeq < expected {
			r.pruner = tsPrunerProjection{Phase: "idle"}
			return nil
		}
		overlapTo := min(seg.ToSeq, r.pruneToPG)
		if err := r.svc.verifyPruneSegmentOverlap(r.ctx, seg, expected, overlapTo); err != nil {
			r.pruner = tsPrunerProjection{Phase: "idle"}
			return nil
		}
		expected = overlapTo + 1
	}
	if expected <= r.pruneToPG {
		r.pruner = tsPrunerProjection{Phase: "idle"}
		return nil
	}
	r.pruner.Phase = "verified"
	return nil
}

func (r *transcriptSegmentsReplay) applyExportOrLifecycleOp(cmd harnesstrace.Command) error {
	switch cmd.Op {
	case "deleteSession":
		if _, err := r.pool.Exec(r.ctx, `UPDATE sessions SET status = 'terminated' WHERE uuid = $1`, r.sessionUUID); err != nil {
			return err
		}
		if _, err := r.database.DeleteSession(r.ctx, r.wsUUID, r.sessionExternalID); err != nil {
			return err
		}
		r.deletedCache = true
		r.lastExport = []int{}
		r.lastExportTail = 0
		return nil
	case "gc":
		id, _ := strconv.Atoi(cmd.Args[0])
		meta := r.segMeta[id]
		r.objects.mu.Lock()
		delete(r.objects.blobs, meta.objectKey)
		r.objects.mu.Unlock()
		if _, err := r.pool.Exec(r.ctx, `DELETE FROM harness_transcript_segments WHERE uuid = $1`, meta.uuid); err != nil {
			return err
		}
		meta.gcDeleted = true
		meta.abandoned = false
		return nil
	case "exportSnapshot":
		return r.opExportSnapshot()
	case "exportReadTail":
		want := r.exporter.snapshot.TailSeq - r.exporter.snapshot.SealedThroughSeq
		if int64(len(r.exporter.tailRows)) != want {
			return fmt.Errorf("tail rows=%d want=%d", len(r.exporter.tailRows), want)
		}
		r.exporter.phase = "tail_read"
		return nil
	case "exportFinish":
		return r.opExportFinish()
	default:
		return errTSUnhandled
	}
}

func (r *transcriptSegmentsReplay) opExportSnapshot() error {
	var tailRows []db.HarnessTranscriptEntry
	rowSeqs := []int{}
	snapshot, err := r.database.LoadHarnessTranscriptSnapshot(r.ctx, r.sessionUUID, r.threadUUID, exportBatchBytes, func(entry db.HarnessTranscriptEntry) error {
		tailRows = append(tailRows, entry)
		if entry.Kind == string(cloudharness.EntryKindMessage) {
			rowSeqs = append(rowSeqs, r.pgToModel[entry.Seq])
		}
		return nil
	})
	if err != nil {
		return err
	}
	slices.Sort(rowSeqs)
	segIDs := make([]int, 0, len(snapshot.Segments))
	for _, seg := range snapshot.Segments {
		segIDs = append(segIDs, r.uuidToSegID[seg.UUID])
	}
	slices.Sort(segIDs)
	r.exporter = tsExportState{
		phase: "snapshotted", snapshot: snapshot, tailRows: tailRows,
		sealedM: r.pgToModel[snapshot.SealedThroughSeq],
		tailM:   r.pgToModel[snapshot.TailSeq],
		segIDs:  segIDs, rowSeqs: rowSeqs,
	}
	r.exports++
	return nil
}

func (r *transcriptSegmentsReplay) opExportFinish() error {
	collected := make([]int, 0, len(r.exporter.rowSeqs))
	for _, seg := range r.exporter.snapshot.Segments {
		decoded, err := r.svc.readAndDecodeSegment(r.ctx, seg)
		if err != nil {
			return err
		}
		for _, entry := range decoded {
			if entry.Kind == string(cloudharness.EntryKindMessage) {
				collected = append(collected, r.pgToModel[entry.Seq])
			}
		}
	}
	collected = append(collected, r.exporter.rowSeqs...)
	slices.Sort(collected)
	r.lastExport = collected
	r.lastExportTail = r.exporter.tailM
	r.exporter = tsExportState{phase: "idle", segIDs: []int{}, rowSeqs: []int{}}
	return nil
}

func (r *transcriptSegmentsReplay) timeToModel(ts *time.Time) (int, error) {
	if ts == nil {
		return 0, nil
	}
	k, ok := r.tsToModel[ts.UTC().UnixNano()]
	if !ok {
		return 0, fmt.Errorf("unknown message timestamp %s", ts.UTC().Format(time.RFC3339Nano))
	}
	return k, nil
}

func (r *transcriptSegmentsReplay) observeObject(meta *tsSegMeta) string {
	r.objects.mu.Lock()
	data, ok := r.objects.blobs[meta.objectKey]
	r.objects.mu.Unlock()
	if !ok {
		return "none"
	}
	if _, err := Decode(bytes.NewReader(data), meta.expectation); err != nil {
		return "corrupt"
	}
	return "intact"
}

func (r *transcriptSegmentsReplay) observeSegs(deleted bool) (map[string]tsSegProjection, error) {
	type pgSeg struct {
		uuid    string
		state   string
		token   *string
		expired bool
	}
	pgRows := make(map[string]pgSeg)
	rows, err := r.pool.Query(r.ctx, `
		SELECT uuid, state, owner_token, COALESCE(owner_expires_at <= NOW(), false)
		FROM harness_transcript_segments
		WHERE session_uuid = $1 AND thread_uuid = $1`, r.sessionUUID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var row pgSeg
		if err := rows.Scan(&row.uuid, &row.state, &row.token, &row.expired); err != nil {
			return nil, err
		}
		pgRows[row.uuid] = row
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make(map[string]tsSegProjection, len(r.segMeta))
	for id, meta := range r.segMeta {
		if meta.gcDeleted {
			out[strconv.Itoa(id)] = tsSegProjection{
				From: meta.fromModel, To: meta.toModel, State: "deleted", Object: "none",
			}
			continue
		}
		row, ok := pgRows[meta.uuid]
		if !ok {
			return nil, fmt.Errorf("segment %d (%s) missing from PG", id, meta.uuid)
		}
		state := row.state
		token := 0
		expired := false
		if state == "pending" {
			if row.token != nil {
				token = r.tokenToID[*row.token]
			}
			expired = row.expired
		} else if state == "deleting" {
			if meta.abandoned && !deleted {
				state = "abandoned"
			} else {
				state = "gc_pending"
			}
		}
		out[strconv.Itoa(id)] = tsSegProjection{
			From: meta.fromModel, To: meta.toModel, State: state,
			Token: token, Object: r.observeObject(meta), Expired: expired,
		}
	}
	return out, nil
}

func (r *transcriptSegmentsReplay) observe() (tsStateProjection, error) {
	var sessionExists bool
	if err := r.pool.QueryRow(r.ctx, `SELECT EXISTS(SELECT 1 FROM sessions WHERE uuid = $1 AND deleted_at IS NULL)`, r.sessionUUID).Scan(&sessionExists); err != nil {
		return tsStateProjection{}, err
	}
	deleted := !sessionExists
	segs, err := r.observeSegs(deleted)
	if err != nil {
		return tsStateProjection{}, err
	}
	workers := make(map[string]tsWorkerProjection, 2)
	for _, w := range []int{1, 2} {
		wk := r.workers[w]
		workers[strconv.Itoa(w)] = tsWorkerProjection{Phase: wk.phase, Seg: wk.segID, Token: wk.tokenID}
	}
	exporter := tsExporterProjection{
		Phase: r.exporter.phase, Sealed: r.exporter.sealedM, Tail: r.exporter.tailM,
		Segs: r.exporter.segIDs, Rows: r.exporter.rowSeqs,
	}
	if exporter.Segs == nil {
		exporter.Segs = []int{}
	}
	if exporter.Rows == nil {
		exporter.Rows = []int{}
	}
	proj := tsStateProjection{
		Aborts: r.aborts, Deleted: deleted, Discarded: []int{}, Exporter: exporter,
		Exports: r.exports, Faults: r.faults, LastExport: r.lastExport, LastExportTail: r.lastExportTail, NextSeg: r.nextSeg,
		NextToken: r.nextToken, Pruner: r.pruner, Segs: segs, SlowExpiries: r.slowExpiries,
		Turns: r.turns, Visible: []int{}, Workers: workers,
	}
	if deleted {
		return proj, nil
	}
	if err := r.fillLiveState(&proj); err != nil {
		return tsStateProjection{}, err
	}
	return proj, nil
}

func (r *transcriptSegmentsReplay) fillLiveState(proj *tsStateProjection) error {
	var tailPG, compactedPG, sealedPG, prunedPG int64
	var latestAt, prunedLatestAt *time.Time
	err := r.pool.QueryRow(r.ctx, `
		SELECT tail_seq, compacted_through_seq, sealed_through_seq, pruned_through_seq, latest_message_at, pruned_latest_message_at
		FROM harness_thread_hierarchy
		WHERE session_uuid = $1 AND thread_uuid = $1`, r.sessionUUID).
		Scan(&tailPG, &compactedPG, &sealedPG, &prunedPG, &latestAt, &prunedLatestAt)
	if err != nil {
		return err
	}
	var execState *string
	err = r.pool.QueryRow(r.ctx, `
		SELECT execution_state
		FROM harness_thread_state
		WHERE session_uuid = $1 AND thread_uuid = $1`, r.sessionUUID).Scan(&execState)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	active := execState != nil && !slices.Contains([]string{"completed", "failed", "interrupted"}, *execState)
	rows, err := r.pool.Query(r.ctx, `
		SELECT entry_seq FROM harness_conversation_history
		WHERE session_uuid = $1 AND thread_uuid = $1 AND entry_kind IN ('user/message','assistant/message','tool/result','request/header','extension') AND NOT is_replacement
		ORDER BY entry_seq`, r.sessionUUID)
	if err != nil {
		return err
	}
	defer rows.Close()
	visible := []int{}
	for rows.Next() {
		var seq int64
		if err := rows.Scan(&seq); err != nil {
			return err
		}
		visible = append(visible, r.pgToModel[seq])
	}
	if err := rows.Err(); err != nil {
		return err
	}
	slices.Sort(visible)
	discarded := make([]int, 0, len(r.discardedSeqs))
	for m := range r.discardedSeqs {
		discarded = append(discarded, m)
	}
	slices.Sort(discarded)
	proj.Active = active
	proj.TurnStart = r.turnStart
	proj.Tail = r.pgToModel[tailPG]
	proj.Compacted = r.pgToModel[compactedPG]
	proj.Sealed = r.pgToModel[sealedPG]
	proj.Pruned = r.pgToModel[prunedPG]
	latest, err := r.timeToModel(latestAt)
	if err != nil {
		return err
	}
	prunedLatest, err := r.timeToModel(prunedLatestAt)
	if err != nil {
		return err
	}
	proj.Latest = latest
	proj.PrunedLatest = prunedLatest
	proj.Visible = visible
	proj.Discarded = discarded
	proj.LastExport = r.lastExport
	proj.LastExportTail = r.lastExportTail
	return nil
}
