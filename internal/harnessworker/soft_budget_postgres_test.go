//go:build integration

package harnessworker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/superduck-ai/open-managed-agents/internal/billing"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/open-managed-agents/internal/sessions"
	"github.com/superduck-ai/open-managed-agents/internal/testutil/harnesstrace"
)

const softSession = "sesn_soft"
const softLimit = `{"type":"limit","max_list_cost":{"amount":"8","currency":"USD"}}`

type softBudgetState struct {
	Phase    string `json:"phase"`
	Epoch    int64  `json:"epoch"`
	Owner    int64  `json:"owner"`
	Sends    int64  `json:"sends"`
	Checks   int    `json:"checks"`
	AtStart  int64  `json:"atStart"`
	Other    bool   `json:"other"`
	Marked   bool   `json:"marked"`
	First    int64  `json:"first"`
	Second   int64  `json:"second"`
	Tokens   int64  `json:"tokens"`
	Spent    int64  `json:"spent"`
	Replayed bool   `json:"replayed"`
	Stale    bool   `json:"stale"`
	Unknown  bool   `json:"unknown"`
}

type softBudgetReplay struct {
	ctx                  context.Context
	pg                   *pgx.Conn
	store                *db.DB
	ref                  db.HarnessTurnRef
	claim                db.HarnessTurnClaim
	active, old, settled *directModelRun
	final                codesessions.HarnessModelFinal
	server               *httptest.Server
	requests             chan chan int
	reply                chan int
	starts               []string
	cancelSend           context.CancelFunc
	sends                atomic.Int64
	body                 io.ReadCloser
	state                softBudgetState
	closedInline         bool
	stream               bool
	denied               error
	worker               *Worker
}

type budgetStarter struct {
	modelTurnStarter
	replay *softBudgetReplay
}

func (s budgetStarter) StartModelTurn(ctx context.Context, claim db.HarnessTurnClaim, id string, compact bool) (modelTurnSession, error) {
	turn, err := s.modelTurnStarter.StartModelTurn(ctx, claim, id, compact)
	if err != nil {
		return nil, err
	}
	s.replay.state.Checks++
	return budgetTurn{turn, s.replay}, nil
}

type budgetTurn struct {
	modelTurnSession
	replay *softBudgetReplay
}

func (s budgetTurn) CheckRetry(ctx context.Context) error {
	if err := s.modelTurnSession.CheckRetry(ctx); err != nil {
		return err
	}
	s.replay.state.Checks++
	return nil
}

func TestHarnessTraceSoftBudget(t *testing.T) {
	raw := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if raw == "" {
		t.Skip("isolated PostgreSQL required")
	}
	harnesstrace.Run(t, "softBudget", func(t *testing.T, source, data []byte) error {
		r := newSoftBudgetReplay(t, raw, false)
		return harnesstrace.Replay("softBudget", source, data, r.apply, r.observe)
	})
}

func newSoftBudgetReplay(t *testing.T, raw string, stream bool) *softBudgetReplay {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	admin, err := pgx.Connect(ctx, raw)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	schema := "soft_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	t.Cleanup(func() {
		cancel()
		cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		defer admin.Close(cleanup)
		if _, err := admin.Exec(cleanup, "DROP SCHEMA IF EXISTS "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	if _, err = admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	store, err := db.OpenExisting(ctx, config.Config{Database: config.DatabaseConfig{URL: u.String()}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	if err = store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	pg, err := pgx.Connect(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.Close(context.Background()) })
	session := uuid.NewString()
	r := &softBudgetReplay{ctx: ctx, stream: stream, store: store, pg: pg, requests: make(chan chan int, 1), ref: db.HarnessTurnRef{UUID: uuid.NewString(), SessionUUID: session, ThreadUUID: session, OrganizationUUID: uuid.NewString(), WorkspaceUUID: uuid.NewString()}}
	r.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.sends.Add(1)
		reply := make(chan int)
		select {
		case r.requests <- reply:
		case <-ctx.Done():
			return
		}
		if stream {
			w.Header().Set("Content-Type", "text/event-stream")
		} else {
			w.Header().Set("Content-Type", "application/json")
		}
		w.(http.Flusher).Flush()
		select {
		case n := <-reply:
			if stream {
				_, _ = io.WriteString(w, requestStream(n))
				return
			}
			if n == 0 {
				_, _ = io.WriteString(w, `{"type":"error","error":{"type":"rate_limit_error","message":"retry"}}`)
				return
			}
			_, _ = fmt.Fprintf(w, `{"id":"msg_soft","type":"message","usage":{"input_tokens":%d,"output_tokens":0}}`, n)
		case <-req.Context().Done():
		case <-ctx.Done():
		}
	}))
	t.Cleanup(func() {
		cancel()
		if r.body != nil {
			_ = r.body.Close()
		}
		r.server.Close()
	})
	return r
}

func (r *softBudgetReplay) seedSession() error {
	ref := r.ref
	_, err := r.pg.Exec(r.ctx, `INSERT INTO sessions(uuid,external_id,organization_uuid,workspace_uuid,created_by_api_key_uuid,environment_uuid,environment_external_id,agent_uuid,agent_external_id,agent_version,agent_snapshot,status,execution_runtime,budget)
 VALUES($1,$2,$3,$4,gen_random_uuid(),gen_random_uuid(),'env_soft',gen_random_uuid(),'agent_soft',1,'{}','running',$5,$6)`, ref.SessionUUID, softSession, ref.OrganizationUUID, ref.WorkspaceUUID, sessioncontract.CloudHarnessRuntime, softLimit)
	if err != nil {
		return err
	}
	_, err = r.pg.Exec(r.ctx, `INSERT INTO code_sessions(external_id,organization_uuid,workspace_uuid,session_uuid,session_external_id,environment_uuid,environment_external_id,metadata,current_worker_epoch,status)
 SELECT 'cse_soft',organization_uuid,workspace_uuid,uuid,external_id,environment_uuid,environment_external_id,jsonb_build_object('config',jsonb_build_object('worker_transport',$2::text)),1,'active' FROM sessions WHERE uuid=$1`, ref.SessionUUID, sessioncontract.CloudHarnessRuntime)
	if err != nil {
		return err
	}
	_, err = r.pg.Exec(r.ctx, `INSERT INTO session_threads(external_id,organization_uuid,workspace_uuid,session_uuid,session_external_id,agent_snapshot,status)
 SELECT 'sthr_soft',organization_uuid,workspace_uuid,uuid,external_id,'{}','running' FROM sessions WHERE uuid=$1`, ref.SessionUUID)
	if err != nil {
		return err
	}
	return nil
}

func (r *softBudgetReplay) seed() error {
	if err := r.seedSession(); err != nil {
		return err
	}
	ref := r.ref
	_, err := r.store.AppendSessionUserEvents(r.ctx, ref.WorkspaceUUID, softSession, []db.SessionEvent{{UUID: ref.UUID, ExternalID: "sevt_soft", EventType: "user.message", CreatedAt: time.Now().UTC(), Payload: json.RawMessage(`{"content":[{"type":"text","text":"hello"}]}`)}}, nil, nil, nil)
	if err != nil {
		return err
	}
	r.state.Phase = "ready"
	if err = r.claimTurn(true); err != nil {
		return err
	}
	r.state.Owner = r.claim.Lease.Epoch
	return nil
}

func (r *softBudgetReplay) claimTurn(newWorker bool) error {
	delivery := db.HarnessTurnDelivery{InputUUID: r.ref.UUID}
	if r.final.DeferredRetry != nil {
		task, state, err := r.store.HarnessTurnTask(r.ctx, r.ref)
		if err != nil || state != "pending" || task.InputUUID == "" || task.InputUUID == r.ref.UUID {
			return fmt.Errorf("deferred retry state %s, input %q: %v", state, task.InputUUID, err)
		}
		delivery.InputUUID = task.InputUUID
	}
	c, err := r.store.ClaimHarnessTurn(r.ctx, r.ref, delivery, uuid.NewString(), time.Now().Add(time.Minute))
	if err != nil {
		return err
	}
	if c.Lease.Epoch <= r.claim.Lease.Epoch {
		return fmt.Errorf("claim did not advance epoch: %d", c.Lease.Epoch)
	}
	if r.final.DeferredRetry != nil && (c.LLMRetry == nil || c.LLMRetry.RetryID != r.final.DeferredRetry.RetryID) {
		return errors.New("lost deferred retry")
	}
	r.claim = c
	if newWorker {
		worker, _ := newDirectTestWorker(r.server.URL)
		worker.database = r.store
		if r.stream {
			worker.directModels.WithTokenLedger(r.store)
		}
		worker.logger = slog.Default()
		r.worker = &worker
		calculator := billing.NewCalculator(map[string]billing.ModelPrice{"test/priced": {Rates: &billing.Rates{Input: new("20000"), Output: new("0")}}})
		service := codesessions.NewHarnessService(r.store, nil).WithBilling(calculator)
		sessions.NewHandler(config.Config{}, r.store, service, nil, nil, nil, nil)
		worker.turnStarter = budgetStarter{codeSessionTurnStarter{service: service}, r}
	}
	r.old = r.active
	r.active, err = r.worker.beginDirectCall(c, modelConfig{}, false)
	return err
}

func (r *softBudgetReplay) send(run *directModelRun) error {
	ctx, cancel := context.WithCancel(r.ctx)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://oma.direct.internal/v1/messages", strings.NewReader(`{"model":"test/priced","messages":[]}`))
	if err != nil {
		cancel()
		return err
	}
	resp, err := run.client.Do(req)
	if err != nil {
		cancel()
		return err
	}
	select {
	case r.reply = <-r.requests:
	case <-ctx.Done():
		cancel()
		_ = resp.Body.Close()
		return ctx.Err()
	}
	r.cancelSend = cancel
	r.starts = append(r.starts, run.session.Request().StartID)
	r.body = resp.Body
	r.state.Phase = "running"
	r.state.AtStart = r.state.Spent
	r.state.Owner = r.claim.Lease.Epoch
	return nil
}

func (r *softBudgetReplay) admit() error {
	err := r.send(r.active)
	if !errors.Is(err, db.ErrSessionBudgetReached) {
		return err
	}
	if err = r.active.admissionFailure(r.ctx); !errors.Is(err, db.ErrSessionBudgetReached) {
		return fmt.Errorf("admission failure: %v", err)
	}
	if r.active.opened() {
		r.closedInline = true
	}
	r.denied = err
	r.state.Phase = "denied"
	return nil
}

func (r *softBudgetReplay) park(expired bool) error {
	msg := &stubSettleMsg{}
	task, err := r.worker.settle(r.ctx, r.claim, msg, workResult{runErr: r.denied})
	if expired {
		if task != nil || !errors.Is(err, db.ErrWorkerEpochMismatch) || !errors.Is(err, errNeedsRedelivery) || msg.acked != 0 || len(msg.delays) != 1 {
			return fmt.Errorf("expired worker ack=%d nak=%d err=%v", msg.acked, len(msg.delays), err)
		}
		r.state.Stale = true
		return r.crash()
	}
	if task != nil || err != nil || msg.acked != 1 || len(msg.delays) != 0 {
		return fmt.Errorf("park ack=%d nak=%d err=%v", msg.acked, len(msg.delays), err)
	}
	r.state.Phase = "blocked"
	return nil
}

func (r *softBudgetReplay) respond(n int) error {
	select {
	case r.reply <- n:
	case <-r.ctx.Done():
		return r.ctx.Err()
	}
	if err := r.body.Close(); err != nil {
		return err
	}
	r.cancelSend()
	r.body = nil
	return nil
}

func (r *softBudgetReplay) complete(n int) error {
	if err := r.respond(n); err != nil {
		return err
	}
	facts, ok := r.active.facts()
	if !ok {
		return errors.New("no response facts")
	}
	if n == 0 {
		r.state.Phase = "inline"
		return nil
	}
	if facts.Usage.InputTokens == nil || *facts.Usage.InputTokens != int64(n) {
		return fmt.Errorf("missing %d input tokens", n)
	}
	final := codesessions.HarnessModelFinal{Facts: facts}
	if n == 1 {
		final.Facts.ErrorType = "incomplete_response"
		final.DeferredRetry = &db.HarnessLLMRetryState{TurnUUID: r.ref.UUID, StepNumber: r.claim.StepNumber, Provider: "test", PolicyKey: "test", RetryID: "paid", Retry: 1}
		r.state.Phase = "deferred"
	} else {
		final.Next = codesessions.HarnessModelDone
		final.Blocks = []codesessions.HarnessModelBlock{{Text: "ok"}}
		r.state.Phase = "finished"
	}
	r.final = final
	r.settled = r.active
	return r.active.finish(r.ctx, final)
}

func (r *softBudgetReplay) apply(c harnesstrace.Command) error {
	switch c.Op {
	case "init":
		return r.seed()
	case "start", "retryInline", "restart":
		return r.admit()
	case "retryDeferred":
		if err := r.claimTurn(false); err != nil {
			return err
		}
		return r.admit()
	case "park":
		return r.park(false)
	case "loseAtPark":
		if _, err := r.pg.Exec(r.ctx, `UPDATE harness_thread_leases SET expires_at=statement_timestamp() WHERE turn_uuid=$1`, r.ref.UUID); err != nil {
			return err
		}
		return r.park(true)
	case "transient":
		return r.complete(0)
	case "deferRetry":
		return r.complete(1)
	case "finish":
		return r.complete(3)
	case "finishOther":
		now := time.Now().UTC()
		_, err := r.store.AppendSessionEvents(r.ctx, r.ref.WorkspaceUUID, softSession, []db.SessionEvent{{UUID: uuid.NewString(), ExternalID: "sevt_other", EventType: "span.model_request_end", CreatedAt: now, ProcessedAt: now, Payload: json.RawMessage(`{"type":"span.model_request_end","model":"test/priced","billing":{"currency":"USD","list_cost":"0.080000"},"model_usage":{"input_tokens":4,"output_tokens":0},"_model_price":{"rates":{"input":"20000","output":"0"}}}`)}}, nil)
		return err
	case "mark":
		session, found, err := r.store.GetSession(r.ctx, r.ref.WorkspaceUUID, softSession)
		if err != nil || !found {
			return fmt.Errorf("mark session found=%t: %v", found, err)
		}
		now := time.Now().UTC()
		_, err = r.store.AppendSessionBudgetReachedEvents(r.ctx, r.ref.WorkspaceUUID, softSession, []db.SessionEvent{{UUID: uuid.NewString(), ExternalID: "sevt_mark", EventType: "session.status_idle", CreatedAt: now, ProcessedAt: now, Payload: json.RawMessage(`{"type":"session.status_idle","stop_reason":{"type":"budget_reached"}}`)}}, db.SessionBudgetTransition{Budget: session.Budget, ReachedAt: now})
		return err
	case "crash":
		return r.crash()
	case "takeover":
		r.state.Phase = "recovered"
		return r.claimTurn(true)
	case "staleWorker":
		err := r.send(r.old)
		if !errors.Is(err, db.ErrWorkerEpochMismatch) {
			return fmt.Errorf("stale worker: %v", err)
		}
		r.state.Stale = true
	case "replay":
		err := r.settled.finish(r.ctx, r.final)
		if !errors.Is(err, db.ErrWorkerEpochMismatch) && !(r.state.Phase == "finished" && errors.Is(err, db.ErrNotFound)) {
			return fmt.Errorf("repeat settlement: %v", err)
		}
		r.state.Replayed = true
	default:
		return fmt.Errorf("unsupported %s", c.Op)
	}
	return nil
}

func (r *softBudgetReplay) observe() (softBudgetState, error) {
	s := &r.state
	s.Sends = r.sends.Load()
	var phase string
	var live bool
	err := r.pg.QueryRow(r.ctx, `SELECT hts.worker_epoch,hts.execution_state,COALESCE(l.expires_at>clock_timestamp(),false)
 FROM harness_thread_state hts LEFT JOIN harness_thread_leases l ON l.session_uuid=hts.session_uuid AND l.thread_uuid=hts.thread_uuid
 WHERE hts.execution_input_uuid=$1`, r.ref.UUID).Scan(&s.Epoch, &phase, &live)
	if err != nil {
		return *s, err
	}
	want := "running"
	switch s.Phase {
	case "finished":
		want = "completed"
	case "blocked":
		want = db.HarnessWaitingBudget
	case "deferred":
		want = "pending"
	case "lost":
		if r.final.DeferredRetry != nil {
			want = "pending"
		}
	}
	if phase != want || live != (want == "running" && s.Phase != "lost") {
		return *s, fmt.Errorf("%s: db phase=%s live=%t", s.Phase, phase, live)
	}
	session, found, err := r.store.GetSession(r.ctx, r.ref.WorkspaceUUID, softSession)
	if err != nil || !found {
		return *s, fmt.Errorf("session found=%t: %v", found, err)
	}
	s.Marked = session.BudgetReachedAt != nil
	totals, err := r.store.SumSessionUsageTotals(r.ctx, r.ref.WorkspaceUUID, softSession)
	if err != nil {
		return *s, err
	}
	s.Tokens = totals.InputTokens
	var starts, ends, nonOrphanEnds, records, ledgerTokens, ledgerCents int64
	var first, second string
	if len(r.starts) > 0 {
		first = r.starts[0]
	}
	if len(r.starts) > 1 {
		second = r.starts[1]
		if first == second {
			first = ""
		}
	}
	err = r.pg.QueryRow(r.ctx, `SELECT
 count(*) FILTER (WHERE event_type='span.model_request_start'),
 count(*) FILTER (WHERE event_type='span.model_request_end'),
 count(*) FILTER (WHERE event_type='span.model_request_end' AND (payload ? 'model_usage' OR COALESCE(payload->'error'->>'type','') <> 'incomplete_response')),
 count(*) FILTER (WHERE external_id='sevt_other')=1,
 COALESCE(sum((payload->'billing'->>'list_cost')::numeric*100),0)::bigint,
 COALESCE(sum((payload->'model_usage'->>'input_tokens')::bigint) FILTER(WHERE payload->>'model_request_start_id'=$2),0),
 COALESCE(sum((payload->'model_usage'->>'input_tokens')::bigint) FILTER(WHERE payload->>'model_request_start_id'=$3),0)
 FROM session_events WHERE session_uuid=$1 AND deleted_at IS NULL AND event_type IN ('span.model_request_start','span.model_request_end')`, r.ref.SessionUUID, first, second).Scan(&starts, &ends, &nonOrphanEnds, &s.Other, &s.Spent, &s.First, &s.Second)
	if err != nil {
		return *s, err
	}
	err = r.pg.QueryRow(r.ctx, `SELECT count(*), COALESCE(sum(input_tokens),0),COALESCE(sum(model_cents),0)
 FROM usage_records WHERE session_uuid=$1 AND source='managed_agents'`, r.ref.SessionUUID).Scan(&records, &ledgerTokens, &ledgerCents)
	if err != nil {
		return *s, err
	}
	if records != ends || starts-ends > 1 || ledgerTokens != s.Tokens || ledgerCents != s.Spent || totals.ModelCostUSD != fmt.Sprintf("%.6f", float64(s.Spent)/100) {
		return *s, fmt.Errorf("ledger records=%d tokens=%d cents=%d, starts=%d ends=%d tokens=%d cents=%d cost=%s", records, ledgerTokens, ledgerCents, starts, ends, s.Tokens, s.Spent, totals.ModelCostUSD)
	}
	wantStarts := s.Sends
	if s.Sends == 2 && s.Owner == 1 {
		wantStarts--
	}
	if starts != wantStarts || int64(len(r.starts)) != s.Sends {
		return *s, fmt.Errorf("starts=%d sends=%d send IDs=%v", starts, s.Sends, r.starts)
	}
	wantEnds := int64(0)
	if s.Other {
		wantEnds++
	}
	if r.final.DeferredRetry != nil || s.First == 1 {
		wantEnds++
	}
	if s.Phase == "finished" || r.closedInline {
		wantEnds++
	}
	if nonOrphanEnds != wantEnds {
		return *s, fmt.Errorf("model ends=%d (total=%d) want %d", nonOrphanEnds, ends, wantEnds)
	}
	return *s, nil
}

func (r *softBudgetReplay) crash() error {
	if r.body != nil {
		r.cancelSend()
		_ = r.body.Close()
		r.body = nil
		r.state.Unknown = true
	}
	r.state.Phase = "lost"
	return r.expireLease()
}

func (r *softBudgetReplay) expireLease() error {
	_, err := r.pg.Exec(r.ctx, `UPDATE harness_thread_leases l SET expires_at=statement_timestamp() FROM harness_thread_state hts WHERE l.session_uuid=hts.session_uuid AND l.thread_uuid=hts.thread_uuid AND l.turn_uuid=$1 AND hts.execution_state='running'`, r.ref.UUID)
	return err
}

type recoveryAckMessage struct {
	shutdownMessage
	acks int
}

func (m *recoveryAckMessage) DoubleAck(ctx context.Context) error {
	m.acks++
	return ctx.Err()
}

func TestHarnessDeadlineRecoveryPostgres(t *testing.T) {
	raw := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if raw == "" {
		t.Skip("isolated PostgreSQL required")
	}
	r := newSoftBudgetReplay(t, raw, true)
	if err := r.seed(); err != nil {
		t.Fatal(err)
	}
	if err := r.send(r.active); err != nil {
		t.Fatal(err)
	}
	expired, cancel := context.WithDeadline(r.ctx, time.Now().Add(-time.Second))
	defer cancel()
	r.cancelSend()
	r.active.closeIfUnfinished(expired)
	msg := &recoveryAckMessage{}
	next, err := r.worker.settle(expired, r.claim, msg, workResult{serving: true, runErr: expired.Err()})
	if err != nil || next != nil || msg.acks != 1 || len(msg.delays) != 0 || msg.immediate != 0 {
		t.Fatalf("expected recovery ACK: %+v %v %v", msg, next, err)
	}
	task, state, err := r.store.HarnessTurnTask(r.ctx, r.ref)
	if err != nil || state != "pending" || !task.WakePending || task.InputUUID == "" {
		t.Fatalf("recovery missing %+v %s %v", task, state, err)
	}
	if _, err = r.store.ClaimHarnessTurn(r.ctx, r.ref, db.HarnessTurnDelivery{InputUUID: r.ref.UUID}, uuid.NewString(), time.Now().Add(time.Minute)); !errors.Is(err, db.ErrInvalidState) {
		t.Fatalf("old delivery accepted: %v", err)
	}
	c, err := r.store.ClaimHarnessTurn(r.ctx, r.ref, db.HarnessTurnDelivery{InputUUID: task.InputUUID}, uuid.NewString(), time.Now().Add(time.Minute))
	if err != nil || c.Lease.Epoch <= r.claim.Lease.Epoch || c.StepNumber != r.claim.StepNumber {
		t.Fatalf("recovery claim failed: %v", err)
	}
}
