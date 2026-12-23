//go:build integration

package codesessions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type sweepSender struct {
	blocked  map[string]bool
	attempts map[string]int
}

var errSweepSend = errors.New("publication failed")

func (s *sweepSender) SendToInputQueue(_ context.Context, _ cloudharness.InputMessage, id string) error {
	s.attempts[id]++
	if s.blocked[id] {
		return errSweepSend
	}
	return nil
}

func sweepFixture(t *testing.T, n int) (*Handler, *sql.DB, *sweepSender) {
	t.Helper()
	address := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if address == "" {
		t.Skip("isolated PostgreSQL required")
	}
	u, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	admin, err := sql.Open("pgx", address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	schema := "sweep_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	ctx := t.Context()
	if _, err = admin.ExecContext(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.ExecContext(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	var cfg config.Config
	cfg.Database.URL = u.String()
	cfg.Database.MaxConns = 8
	store, err := db.OpenExisting(ctx, cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	if err = store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("pgx", u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	seedSweep(t, raw, n)
	sender := &sweepSender{blocked: map[string]bool{}, attempts: map[string]int{}}
	return &Handler{service: &Service{db: store, harnessInputs: func(db.Session) cloudharness.InputSender { return sender }}}, raw, sender
}

func seedSweep(t *testing.T, raw *sql.DB, n int) {
	t.Helper()
	_, err := raw.ExecContext(t.Context(), `WITH seeded AS (
 INSERT INTO sessions (external_id,organization_uuid,workspace_uuid,created_by_api_key_uuid,environment_uuid,environment_external_id,agent_uuid,agent_external_id,agent_version,agent_snapshot,status,execution_runtime)
 SELECT 'sesn_sweep_'||gen_random_uuid(),gen_random_uuid(),gen_random_uuid(),gen_random_uuid(),gen_random_uuid(),'env_sweep',gen_random_uuid(),'agent_sweep',1,'{}','running','cloud_harness' FROM generate_series(1,$1::int) i
 RETURNING uuid
 ), states AS (
 INSERT INTO harness_thread_state (session_uuid,thread_uuid,execution_input_uuid,worker_epoch,execution_state,attempts,task_kind)
 SELECT uuid,uuid,gen_random_uuid(),1,'running',1,'' FROM seeded
 RETURNING session_uuid,thread_uuid,execution_input_uuid,worker_epoch
 )
 INSERT INTO harness_thread_leases (session_uuid,thread_uuid,turn_uuid,worker_epoch,expires_at)
 SELECT session_uuid,thread_uuid,execution_input_uuid,worker_epoch,now()-interval '1 minute' FROM states`, n)
	if err != nil {
		t.Fatal(err)
	}
}

func TestHarnessSweepRoundPostgres(t *testing.T) {
	h, raw, sender := sweepFixture(t, 65)
	ctx := t.Context()
	if err := h.recoverExpiredHarnessTurns(ctx); err != nil {
		t.Fatal(err)
	}
	wakes, err := h.service.db.ListReadyHarnessInputs(ctx, 65)
	if err != nil || len(wakes) != 65 {
		t.Fatalf("initial wakes=%d: %v", len(wakes), err)
	}
	for _, w := range wakes[:64] {
		sender.blocked[w.InputUUID] = true
	}
	if err = h.publishReadyHarnessResumes(ctx); !errors.Is(err, errSweepSend) {
		t.Fatalf("missing send error: %v", err)
	}
	seedSweep(t, raw, 64)
	if err = h.recoverExpiredHarnessTurns(ctx); err != nil {
		t.Fatal(err)
	}
	if err = h.publishReadyHarnessResumes(ctx); err != nil {
		t.Fatal(err)
	}
	if len(sender.attempts) != 65 || sender.attempts[wakes[64].InputUUID] != 1 {
		t.Fatal("round crossed its initial upper bound")
	}
	assertSweepWakes(t, h, 128)
	clear(sender.blocked)
	sender.blocked[wakes[0].InputUUID] = true
	if err = h.publishReadyHarnessResumes(ctx); !errors.Is(err, errSweepSend) {
		t.Fatalf("missing mixed batch failure: %v", err)
	}
	if sender.attempts[wakes[0].InputUUID] != 2 {
		t.Fatal("failed input repeated within a single pass")
	}
	assertSweepWakes(t, h, 1)
	clear(sender.blocked)
	if err = h.publishReadyHarnessResumes(ctx); err != nil {
		t.Fatal(err)
	}
	assertSweepWakes(t, h, 0)
}

func TestHarnessSweepBlockedPrefixPostgres(t *testing.T) {
	for _, blocked := range []int{64, 512} {
		t.Run(fmt.Sprint(blocked), func(t *testing.T) {
			h, _, sender := sweepFixture(t, blocked+1)
			ctx := t.Context()
			for range 2 {
				if err := h.recoverExpiredHarnessTurns(ctx); err != nil {
					t.Fatal(err)
				}
			}
			wakes, err := h.service.db.ListReadyHarnessInputs(ctx, blocked+1)
			if err != nil || len(wakes) != blocked+1 {
				t.Fatalf("wakes=%d err=%v", len(wakes), err)
			}
			for _, w := range wakes[:blocked] {
				sender.blocked[w.InputUUID] = true
			}
			target := wakes[blocked].InputUUID
			for range blocked/64 + 1 {
				err = h.publishReadyHarnessResumes(ctx)
				if err != nil && !errors.Is(err, errSweepSend) {
					t.Fatal(err)
				}
				if sender.attempts[target] > 0 {
					break
				}
			}
			if sender.attempts[target] != 1 || len(sender.attempts) != blocked+1 {
				t.Fatalf("healthy attempts=%d, distinct tried=%d", sender.attempts[target], len(sender.attempts))
			}
			clear(sender.blocked)
			for range 2 {
				if err = h.publishReadyHarnessResumes(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if left, err := h.service.db.ListReadyHarnessInputs(ctx, 1); err != nil || len(left) != 0 {
				t.Fatalf("unpublished after retry: %v %v", left, err)
			}
		})
	}
}

func TestHarnessSweepConcurrentPostgres(t *testing.T) {
	h, raw, _ := sweepFixture(t, 513)
	ctx := t.Context()
	tx, err := raw.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `SELECT session_uuid FROM harness_thread_state ORDER BY session_uuid LIMIT 1 FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	counts := make(chan int, 4)
	for range 4 {
		wg.Go(func() {
			total := 0
			for range 8 {
				n, err := h.service.db.RecoverExpiredHarnessTurns(ctx, 64)
				if err != nil {
					t.Error(err)
					break
				}
				total += n
				if n < 64 {
					break
				}
			}
			counts <- total
		})
	}
	wg.Wait()
	close(counts)
	total := 0
	for n := range counts {
		total += n
	}
	if total != 512 {
		t.Fatalf("recovered %d while locked", total)
	}
	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []int{1, 0} {
		if n, err := h.service.db.RecoverExpiredHarnessTurns(ctx, 64); err != nil || n != want {
			t.Fatalf("after unlock=%d want=%d err=%v", n, want, err)
		}
	}
	assertSweepWakes(t, h, 513)
}

func assertSweepWakes(t *testing.T, h *Handler, want int) {
	t.Helper()
	wakes, err := h.service.db.ListReadyHarnessInputs(t.Context(), want+1)
	if err != nil || len(wakes) != want {
		t.Fatalf("wakes=%d want=%d err=%v", len(wakes), want, err)
	}
	seen := map[string]bool{}
	for _, w := range wakes {
		if w.InputUUID == "" || seen[w.InputUUID] || w.Kind != db.HarnessTurnRecovery {
			t.Fatalf("invalid wake %+v", w)
		}
		seen[w.InputUUID] = true
	}
}

func TestHarnessSweepBoundaryPostgres(t *testing.T) {
	h, _, sender := sweepFixture(t, 513)
	for _, want := range []int{512, 513} {
		if err := h.recoverExpiredHarnessTurns(t.Context()); err != nil {
			t.Fatal(err)
		}
		assertSweepWakes(t, h, want)
	}
	for _, want := range []int{512, 513} {
		if err := h.publishReadyHarnessResumes(t.Context()); err != nil {
			t.Fatal(err)
		}
		if len(sender.attempts) != want {
			t.Fatalf("published %d want %d", len(sender.attempts), want)
		}
		assertSweepWakes(t, h, 513-want)
	}
}

type acceptedSweepSender struct {
	*sweepSender
	accepted string
}

func (s *acceptedSweepSender) SendToInputQueueWithRoute(ctx context.Context, message cloudharness.InputMessage, id string, direct bool) (bool, error) {
	if direct {
		s.accepted = id
		return true, nil
	}
	return false, s.SendToInputQueue(ctx, message, id)
}

func seedQueuedSweepTurns(t *testing.T, raw *sql.DB, h *Handler, n int) []db.HarnessTurn {
	t.Helper()
	ctx := t.Context()
	_, err := raw.ExecContext(ctx, `WITH targets AS (
 SELECT session_uuid FROM harness_thread_state ORDER BY session_uuid LIMIT $1
 ), deleted_leases AS (
 DELETE FROM harness_thread_leases WHERE session_uuid IN (SELECT session_uuid FROM targets)
 ), deleted_wakes AS (
 DELETE FROM harness_thread_wakes WHERE session_uuid IN (SELECT session_uuid FROM targets)
 ), queued AS (
 DELETE FROM harness_thread_state WHERE session_uuid IN (SELECT session_uuid FROM targets)
 RETURNING session_uuid
 ), active AS (
 INSERT INTO code_sessions (external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, environment_uuid, environment_external_id, status, metadata, current_worker_epoch)
 SELECT 'cse_'||s.uuid, s.organization_uuid,s.workspace_uuid,s.uuid,s.external_id,s.environment_uuid,s.environment_external_id,'active','{}',1 FROM sessions s JOIN queued q ON q.session_uuid=s.uuid
 RETURNING organization_uuid, session_uuid)
 INSERT INTO harness_turns (turn_uuid,organization_uuid,session_uuid,thread_uuid,input_message,created_at)
 SELECT gen_random_uuid(),organization_uuid,session_uuid,session_uuid,'{"text":"queued"}',now()-interval '1 minute' FROM active`, n)
	if err != nil {
		t.Fatal(err)
	}
	turns, err := h.service.db.ListDispatchableHarnessTurns(ctx, n)
	if err != nil || len(turns) != n {
		t.Fatalf("initial turns=%d: %v", len(turns), err)
	}
	return turns
}

func TestHarnessSweepAcceptedTurnBehindFailuresPostgres(t *testing.T) {
	h, raw, sender := sweepFixture(t, 66)
	ctx := t.Context()
	turns := seedQueuedSweepTurns(t, raw, h, 65)
	var err error
	for _, turn := range turns[:64] {
		sender.blocked[turn.Ref.UUID] = true
	}
	receiver := &acceptedSweepSender{sweepSender: sender}
	h.service.harnessInputs = func(db.Session) cloudharness.InputSender { return receiver }
	target := turns[64]
	if err = h.service.publishHarnessTurn(ctx, target, h.service.db.MarkHarnessTurnPublished); err != nil || receiver.accepted != target.Ref.UUID {
		t.Fatalf("direct acceptance: %v", err)
	}
	for range 2 {
		if err = h.recoverExpiredHarnessTurns(ctx); err != nil {
			t.Fatal(err)
		}
		if err = h.publishReadyHarnessResumes(ctx); err != nil {
			t.Fatal(err)
		}
		if err = h.publishDispatchableHarnessTurns(ctx); err != nil && !errors.Is(err, errSweepSend) {
			t.Fatal(err)
		}
	}
	got, found, err := h.service.db.FindHarnessTurn(ctx, target.Ref)
	if err != nil || !found || got.PublishedAt == nil || sender.attempts[target.Ref.UUID] != 1 {
		t.Fatalf("after Accepted loss and two ticks: attempts=%d published=%t err=%v", sender.attempts[target.Ref.UUID], got.PublishedAt != nil, err)
	}
	assertSweepWakes(t, h, 0)
	clear(sender.blocked)
	if err = h.publishDispatchableHarnessTurns(ctx); err != nil {
		t.Fatal(err)
	}
	if left, err := h.service.db.ListDispatchableHarnessTurns(ctx, 65); err != nil || len(left) != 0 {
		t.Fatalf("turns after repair=%d: %v", len(left), err)
	}
}

func TestHarnessSweepRollbackPostgres(t *testing.T) {
	h, raw, sender := sweepFixture(t, 128)
	ctx := t.Context()
	_, err := raw.ExecContext(ctx, `CREATE SEQUENCE sweep_updates;
CREATE FUNCTION interrupt_sweep() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF nextval('sweep_updates') = 96 THEN RAISE EXCEPTION 'interrupt second batch'; END IF;
 RETURN NEW;
END $$;
CREATE TRIGGER interrupt_sweep BEFORE UPDATE ON harness_thread_state
FOR EACH ROW WHEN (NEW.execution_state = 'pending') EXECUTE FUNCTION interrupt_sweep()`)
	if err != nil {
		t.Fatal(err)
	}
	if err = h.recoverExpiredHarnessTurns(ctx); err == nil || !strings.Contains(err.Error(), "interrupt second batch") {
		t.Fatalf("expected injected failure, got %v", err)
	}
	assertSweepWakes(t, h, 64)
	var untouched int
	err = raw.QueryRowContext(ctx, `SELECT count(*) FROM harness_thread_state hts
 JOIN harness_thread_leases l ON l.session_uuid = hts.session_uuid AND l.thread_uuid = hts.thread_uuid
 WHERE hts.execution_state = 'running' AND l.expires_at IS NOT NULL
 AND hts.resume_input_uuid IS NULL AND hts.resume_input_kind = ''
 AND NOT EXISTS (SELECT 1 FROM harness_thread_wakes w WHERE w.session_uuid = hts.session_uuid AND w.thread_uuid = hts.thread_uuid)`).Scan(&untouched)
	if err != nil || untouched != 64 {
		t.Fatalf("intact running turns=%d err=%v", untouched, err)
	}
	if err = h.recoverExpiredHarnessTurns(ctx); err != nil {
		t.Fatal(err)
	}
	assertSweepWakes(t, h, 128)
	finishSweep(t, h, sender, 128)
}

func finishSweep(t *testing.T, h *Handler, sender *sweepSender, total int) {
	t.Helper()
	for range 2 {
		if err := h.recoverExpiredHarnessTurns(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := h.publishReadyHarnessResumes(t.Context()); err != nil {
			t.Fatal(err)
		}
		assertSweepWakes(t, h, 0)
		if len(sender.attempts) != total {
			t.Fatalf("distinct sends=%d want=%d", len(sender.attempts), total)
		}
		for id, n := range sender.attempts {
			if n != 1 {
				t.Fatalf("wake %s sent %d times", id, n)
			}
		}
	}
}

func TestHarnessSweepBatchSizesPostgres(t *testing.T) {
	for _, size := range []int{63, 64, 65, 512, 513, 2000} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			h, raw, sender := sweepFixture(t, size)
			ctx := t.Context()
			if _, err := raw.ExecContext(ctx, `CREATE TABLE original_turns AS SELECT session_uuid,thread_uuid,execution_input_uuid,worker_epoch FROM harness_thread_state`); err != nil {
				t.Fatal(err)
			}
			for done := 0; done < size; {
				if err := h.recoverExpiredHarnessTurns(ctx); err != nil {
					t.Fatal(err)
				}
				step := min(512, size-done)
				assertSweepWakes(t, h, step)
				if err := h.publishReadyHarnessResumes(ctx); err != nil {
					t.Fatal(err)
				}
				done += step
				if len(sender.attempts) != done {
					t.Fatalf("published=%d want=%d", len(sender.attempts), done)
				}
				assertSweepWakes(t, h, 0)
				t.Logf("recovered=%d published=%d remaining=%d", step, done, size-done)
			}
			finishSweep(t, h, sender, size)
			var matched int
			err := raw.QueryRowContext(ctx, `SELECT count(DISTINCT hts.resume_input_uuid)
 FROM harness_thread_state hts JOIN original_turns USING(session_uuid,thread_uuid,execution_input_uuid,worker_epoch)
 WHERE hts.execution_state = 'pending' AND hts.resume_input_kind = 'turn_recovery'
 AND NOT EXISTS (SELECT 1 FROM harness_thread_wakes w WHERE w.session_uuid = hts.session_uuid AND w.thread_uuid = hts.thread_uuid)
 AND NOT EXISTS (SELECT 1 FROM harness_thread_leases l WHERE l.session_uuid = hts.session_uuid AND l.thread_uuid = hts.thread_uuid)`).Scan(&matched)
			if err != nil || matched != size {
				t.Fatalf("preserved turns with distinct wakes=%d want=%d err=%v", matched, size, err)
			}
		})
	}
}

type arrivingSweepSender struct {
	*sweepSender
	arrive func()
}

func (s *arrivingSweepSender) SendToInputQueue(ctx context.Context, message cloudharness.InputMessage, id string) error {
	if s.arrive != nil {
		s.arrive()
		s.arrive = nil
	}
	return s.sweepSender.SendToInputQueue(ctx, message, id)
}

func TestHarnessSweepContinuousArrivalsPostgres(t *testing.T) {
	h, raw, sender := sweepFixture(t, 2000)
	ctx := t.Context()
	for range 4 {
		if err := h.recoverExpiredHarnessTurns(ctx); err != nil {
			t.Fatal(err)
		}
	}
	initial, err := h.service.db.ListReadyHarnessInputs(ctx, 2001)
	if err != nil || len(initial) != 2000 {
		t.Fatalf("initial wakes=%d err=%v", len(initial), err)
	}
	for _, w := range initial[:64] {
		sender.blocked[w.InputUUID] = true
	}
	stream := &arrivingSweepSender{sweepSender: sender}
	h.service.harnessInputs = func(db.Session) cloudharness.InputSender { return stream }
	backlog := []int{2064, 1616, 1168, 720, 384, 448, 192, 256, 192, 256, 192, 256}
	for i, want := range backlog {
		tick := i + 1
		stream.arrive = func() {
			seedSweep(t, raw, 64)
			if err := h.recoverExpiredHarnessTurns(ctx); err != nil {
				t.Fatal(err)
			}
		}
		err := h.publishReadyHarnessResumes(ctx)
		if stream.arrive != nil || (err != nil && !errors.Is(err, errSweepSend)) {
			t.Fatalf("tick %d missing arrival or unexpected error: %v", tick, err)
		}
		left := 2000 + 64*tick - len(sender.attempts) + 64
		assertSweepWakes(t, h, left)
		t.Logf("tick=%d outstanding=%d blocked=64", tick, left)
		if tick == 5 {
			for _, w := range initial {
				if sender.attempts[w.InputUUID] != 1 {
					t.Fatalf("first round missed or repeated wake %s", w.InputUUID)
				}
			}
		}
		if tick == 5 && len(sender.attempts) != 2000 {
			t.Fatalf("first round visited %d wakes", len(sender.attempts))
		}
		if left != want {
			t.Fatalf("tick %d backlog=%d want=%d", tick, left, want)
		}
	}
	for id := range sender.blocked {
		if sender.attempts[id] < 2 {
			t.Fatalf("no retry under continuous arrivals for %s", id)
		}
		delete(sender.attempts, id)
	}
	clear(sender.blocked)
	if err := h.publishReadyHarnessResumes(ctx); err != nil {
		t.Fatal(err)
	}
	assertSweepWakes(t, h, 128)
	finishSweep(t, h, sender, 2000+len(backlog)*64)
}

type sweepPublicationBarrier struct {
	arrived chan string
	resume  chan struct{}
}

func (s *sweepPublicationBarrier) SendToInputQueue(ctx context.Context, _ cloudharness.InputMessage, id string) error {
	select {
	case s.arrived <- id:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-s.resume:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestHarnessSweepPublicationOverlapPostgres(t *testing.T) {
	for _, tc := range []struct {
		name       string
		concurrent int
		retry      bool
	}{{"parallel", 2, false}, {"serialized", 1, true}, {"api-only", 0, false}} {
		t.Run(tc.name, func(t *testing.T) {
			h, raw, api := sweepFixture(t, 1)
			turn := seedQueuedSweepTurns(t, raw, h, 1)[0]
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			barrier := &sweepPublicationBarrier{arrived: make(chan string, 3), resume: make(chan struct{})}
			worker := &Service{db: h.service.db, harnessInputs: func(db.Session) cloudharness.InputSender { return barrier }}
			var extra int
			err := h.service.publishHarnessTurn(ctx, turn, func(ctx context.Context, ref db.HarnessTurnRef) error {
				if api.attempts[ref.UUID] != 1 {
					return errors.New("missing initial publication")
				}
				var wg sync.WaitGroup
				defer wg.Wait()
				defer cancel()
				results := make(chan error, tc.concurrent)
				for range tc.concurrent {
					wg.Go(func() { results <- worker.publishDispatchableHarnessTurnsWithRoute(ctx, true, nil) })
				}
				for range tc.concurrent {
					select {
					case id := <-barrier.arrived:
						if id != ref.UUID {
							return fmt.Errorf("unexpected publication %s", id)
						}
						extra++
					case err := <-results:
						return fmt.Errorf("scan returned before sending: %v", err)
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				close(barrier.resume)
				for range tc.concurrent {
					if err := <-results; err != nil {
						return err
					}
				}
				if tc.retry {
					if err := worker.publishDispatchableHarnessTurnsWithRoute(ctx, true, nil); err != nil {
						return err
					}
				}
				return h.service.db.MarkHarnessTurnPublished(ctx, ref)
			})
			if err != nil {
				t.Fatal(err)
			}
			if err = worker.publishDispatchableHarnessTurnsWithRoute(t.Context(), true, nil); err != nil {
				t.Fatal(err)
			}
			got, ok, err := h.service.db.FindHarnessTurn(t.Context(), turn.Ref)
			if err != nil || !ok || got.PublishedAt == nil || len(barrier.arrived) != 0 || extra != tc.concurrent {
				t.Fatalf("published=%t extra=%d late=%d err=%v", got.PublishedAt != nil, extra, len(barrier.arrived), err)
			}
			t.Logf("same turn sends=%d after mark=0", extra+1)
		})
	}
}

func TestHarnessSweepSessionIdlePostgres(t *testing.T) {
	h, raw, sender := sweepFixture(t, 66)
	turns := seedQueuedSweepTurns(t, raw, h, 66)
	ctx := t.Context()
	target := turns[65].Ref
	for _, wrong := range []db.HarnessTurnRef{
		{OrganizationUUID: turns[0].Ref.OrganizationUUID, WorkspaceUUID: target.WorkspaceUUID, SessionUUID: target.SessionUUID},
		{OrganizationUUID: target.OrganizationUUID, WorkspaceUUID: turns[0].Ref.WorkspaceUUID, SessionUUID: target.SessionUUID},
	} {
		if err := h.service.publishDispatchableHarnessTurnsWithRoute(ctx, true, &wrong); err != nil || len(sender.attempts) != 0 {
			t.Fatalf("cross tenant dispatch: %d %v", len(sender.attempts), err)
		}
	}
	if err := h.service.publishDispatchableHarnessTurnsWithRoute(ctx, true, &target); err != nil || len(sender.attempts) != 1 || sender.attempts[target.UUID] != 1 {
		t.Fatalf("session scan: %d %v", len(sender.attempts), err)
	}
	for range 2 {
		if err := h.publishDispatchableHarnessTurns(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for _, turn := range turns {
		if sender.attempts[turn.Ref.UUID] != 1 {
			t.Fatalf("turn %s attempts %d", turn.Ref.UUID, sender.attempts[turn.Ref.UUID])
		}
	}
}

func TestHarnessSweepSessionResumeWakeBehindFailuresPostgres(t *testing.T) {
	h, _, sender := sweepFixture(t, 66)
	ctx := t.Context()
	if err := h.recoverExpiredHarnessTurns(ctx); err != nil {
		t.Fatal(err)
	}
	wakes, err := h.service.db.ListReadyHarnessInputs(ctx, 66)
	if err != nil || len(wakes) != 66 {
		t.Fatalf("wakes=%d err=%v", len(wakes), err)
	}
	for _, w := range wakes[:64] {
		sender.blocked[w.InputUUID] = true
	}
	target := wakes[65]
	for _, wrong := range []db.HarnessTurnRef{
		{OrganizationUUID: wakes[0].Turn.OrganizationUUID, WorkspaceUUID: target.Turn.WorkspaceUUID, SessionUUID: target.Turn.SessionUUID},
		{OrganizationUUID: target.Turn.OrganizationUUID, WorkspaceUUID: wakes[0].Turn.WorkspaceUUID, SessionUUID: target.Turn.SessionUUID},
	} {
		if err := h.service.publishReadyHarnessResumesWithRoute(withResumeWakeScope(ctx, wrong), true); err != nil || len(sender.attempts) != 0 {
			t.Fatalf("cross tenant resume wake: %d %v", len(sender.attempts), err)
		}
	}
	if err := h.service.publishReadyHarnessResumesWithRoute(withResumeWakeScope(ctx, target.Turn), true); err != nil {
		t.Fatal(err)
	}
	if sender.attempts[target.InputUUID] != 1 || len(sender.attempts) != 1 {
		t.Fatalf("session resume wake attempts=%d total=%d", sender.attempts[target.InputUUID], len(sender.attempts))
	}
	second := wakes[64]
	for range 2 {
		err = h.service.publishReadyHarnessResumesWithRoute(ctx, true)
		if err != nil && !errors.Is(err, errSweepSend) {
			t.Fatal(err)
		}
		if sender.attempts[second.InputUUID] > 0 {
			break
		}
	}
	if sender.attempts[second.InputUUID] != 1 {
		t.Fatalf("global direct cursor did not progress past 64 blocked wakes: attempts=%d", sender.attempts[second.InputUUID])
	}
}

func TestHarnessSweepAcceptedResumeGraceAndChoiceHygienePostgres(t *testing.T) {
	h, raw, sender := sweepFixture(t, 2)
	ctx := t.Context()
	if err := h.recoverExpiredHarnessTurns(ctx); err != nil {
		t.Fatal(err)
	}
	wakes, err := h.service.db.ListReadyHarnessInputs(ctx, 2)
	if err != nil || len(wakes) != 2 {
		t.Fatalf("wakes=%d err=%v", len(wakes), err)
	}

	receiver := &acceptedSweepSender{sweepSender: sender}
	h.service.harnessInputs = func(db.Session) cloudharness.InputSender { return receiver }

	directWake := wakes[0]
	if err := h.service.publishHarnessWake(ctx, directWake, true); err != nil || receiver.accepted != directWake.InputUUID {
		t.Fatalf("direct wake publish: accepted=%s err=%v", receiver.accepted, err)
	}
	dueNow, err := h.service.db.ListSessionReadyHarnessInputs(ctx, directWake.Turn, 10)
	if err != nil || len(dueNow) != 0 {
		t.Fatalf("expected 2s fallback grace after Direct Accepted, got ready=%+v err=%v", dueNow, err)
	}
	if _, err = raw.ExecContext(ctx, `UPDATE harness_thread_wakes SET fallback_at = now() - interval '10 milliseconds' WHERE session_uuid = $1`, directWake.Turn.SessionUUID); err != nil {
		t.Fatal(err)
	}
	if err := h.publishReadyHarnessResumes(ctx); err != nil {
		t.Fatal(err)
	}
	if sender.attempts[directWake.InputUUID] != 1 {
		t.Fatalf("expected fallback global publication after grace expiry, attempts=%d", sender.attempts[directWake.InputUUID])
	}

	choiceTurn := wakes[1].Turn
	choiceID := uuid.NewString()
	if _, err = raw.ExecContext(ctx, `WITH updated AS (
		UPDATE harness_thread_state SET execution_state = 'pending', worker_epoch = 1, attempts = 1, task_kind = 'tool', task_uuid = $2::text, tool_uuid = $2::text, resume_input_uuid = $2::text, resume_input_kind = 'choice_response' WHERE session_uuid = $1
		RETURNING session_uuid, thread_uuid, execution_input_uuid, resume_input_uuid, resume_input_kind
	)
	INSERT INTO harness_thread_wakes (session_uuid, thread_uuid, turn_uuid, input_uuid, input_kind, next_dispatch_at, fallback_at)
	SELECT session_uuid, thread_uuid, execution_input_uuid, resume_input_uuid, resume_input_kind, NULL, NULL FROM updated
	ON CONFLICT (session_uuid, thread_uuid) DO UPDATE SET
		id = DEFAULT, turn_uuid = EXCLUDED.turn_uuid, input_uuid = EXCLUDED.input_uuid, input_kind = EXCLUDED.input_kind, next_dispatch_at = NULL, fallback_at = NULL`, choiceTurn.SessionUUID, choiceID); err != nil {
		t.Fatal(err)
	}
	session := db.Session{UUID: choiceTurn.SessionUUID, OrganizationUUID: choiceTurn.OrganizationUUID, WorkspaceUUID: choiceTurn.WorkspaceUUID}
	h.service.harnessInputs = func(db.Session) cloudharness.InputSender { return sender }
	if err := h.service.publishChoiceWake(ctx, session, choiceTurn.ThreadUUID, choiceID); err != nil {
		t.Fatal(err)
	}
	if sender.attempts[choiceID] != 1 {
		t.Fatalf("choice global attempts=%d", sender.attempts[choiceID])
	}
	remaining, err := h.service.db.ListSessionReadyHarnessInputs(ctx, choiceTurn, 10)
	if err != nil || len(remaining) != 0 {
		t.Fatalf("choice wake remained wake_pending after global publish: %+v err=%v", remaining, err)
	}
}
