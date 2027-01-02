//go:build integration

package codesessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/workerevents"
)

func openIsolatedOutboxTestDB(t *testing.T) (*db.DB, *sql.DB) {
	t.Helper()
	baseURL := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if baseURL == "" {
		baseURL = os.Getenv("TEST_DATABASE_URL")
	}
	if baseURL == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}
	adminDB, err := sql.Open("pgx", baseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = adminDB.Close() })
	schema := "outbox_test_" + uuid.NewV4().String()
	schema = sanitizeTestSchema(schema)
	if _, err := adminDB.ExecContext(t.Context(), `CREATE SCHEMA `+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = adminDB.ExecContext(ctx, `DROP SCHEMA IF EXISTS `+schema+` CASCADE`)
	})
	sep := "?"
	for i := 0; i < len(baseURL); i++ {
		if baseURL[i] == '?' {
			sep = "&"
			break
		}
	}
	scopedURL := baseURL + sep + "search_path=" + schema
	store, err := db.Open(t.Context(), config.Config{Database: config.DatabaseConfig{URL: scopedURL}}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	if err := store.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	return store, store.SQLDB()
}

func sanitizeTestSchema(raw string) string {
	out := make([]byte, 0, len(raw))
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_' {
			out = append(out, c)
		}
	}
	return string(out)
}

func TestWorkerInputOutboxSweeperRecoversFailedHandoffPostgres(t *testing.T) {
	store, sqlDB := openIsolatedOutboxTestDB(t)
	orgUUID := uuid.NewV4().String()
	wsUUID := uuid.NewV4().String()
	envUUID := uuid.NewV4().String()
	agentUUID := uuid.NewV4().String()
	sessionUUID := uuid.NewV4().String()
	sessionID := "ses_" + sessionUUID
	codeSessionUUID := uuid.NewV4().String()
	codeSessionID := "cse_" + codeSessionUUID

	if _, err := sqlDB.ExecContext(t.Context(), `
		INSERT INTO sessions (uuid, external_id, organization_uuid, workspace_uuid, environment_uuid, environment_external_id, agent_uuid, agent_external_id, agent_version, agent_snapshot, status, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, 'env_outbox', $6, 'agent_outbox', 1, '{}'::jsonb, 'idle', NOW(), NOW())
	`, sessionUUID, sessionID, orgUUID, wsUUID, envUUID, agentUUID); err != nil {
		t.Fatal(err)
	}
	if _, err := sqlDB.ExecContext(t.Context(), `
		INSERT INTO code_sessions (uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, environment_uuid, environment_external_id, status, worker_status, current_worker_epoch, metadata, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, 'env_outbox', 'active', 'idle', 1, '{"config":{"worker_transport":"claim"}}'::jsonb, NOW(), NOW())
	`, codeSessionUUID, codeSessionID, orgUUID, wsUUID, sessionUUID, sessionID, envUUID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateSessionThreadIfAbsent(t.Context(), db.SessionThread{
		UUID:              uuid.NewV4().String(),
		ExternalID:        "sthr_" + uuid.NewV4().String(),
		OrganizationUUID:  orgUUID,
		WorkspaceUUID:     wsUUID,
		SessionUUID:       sessionUUID,
		SessionExternalID: sessionID,
		AgentSnapshot:     json.RawMessage(`{}`),
		Status:            "idle",
		Usage:             json.RawMessage(`{}`),
		Stats:             json.RawMessage(`{}`),
		CreatedAt:         time.Now().UTC(),
		UpdatedAt:         time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	session, found, err := store.GetSession(t.Context(), wsUUID, sessionID)
	if err != nil || !found {
		t.Fatalf("load session: found=%t err=%v", found, err)
	}

	broker := workerevents.NewMemory()
	service := newTestService(t, store).WithWorkerEventBroker(broker)
	sub, err := broker.Subscribe(t.Context(), codeSessionID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sub.Close() }()

	createdAt := time.Now().UTC().Add(-10 * time.Second).Truncate(time.Microsecond)
	msgNoKeyID := "sevt_outbox_nokey_" + uuid.NewV4().String()
	msgNoKeyPayload := json.RawMessage(`{"id":"` + msgNoKeyID + `","type":"user.message","content":[{"type":"text","text":"recover without idempotency key"}]}`)
	changes1, err := store.AppendSessionUserEvents(t.Context(), wsUUID, sessionID, []db.SessionEvent{{
		UUID:              uuid.NewV4().String(),
		ExternalID:        msgNoKeyID,
		OrganizationUUID:  orgUUID,
		WorkspaceUUID:     wsUUID,
		SessionUUID:       sessionUUID,
		SessionExternalID: sessionID,
		EventType:         "user.message",
		Payload:           msgNoKeyPayload,
		CreatedAt:         createdAt,
	}}, nil, nil, nil, nil)
	if err != nil || len(changes1.Events) == 0 {
		t.Fatalf("commit user.message without key: %+v %v", changes1, err)
	}

	msgKeyID := "sevt_outbox_key_" + uuid.NewV4().String()
	msgKeyPayload := json.RawMessage(`{"id":"` + msgKeyID + `","type":"user.message","content":[{"type":"text","text":"recover with idempotency key"}]}`)
	inputReq := db.SessionInputRequest{Key: "idem-outbox-test", Fingerprint: "fp-outbox-test"}
	changes2, err := store.AppendSessionUserEvents(t.Context(), wsUUID, sessionID, []db.SessionEvent{{
		UUID:              uuid.NewV4().String(),
		ExternalID:        msgKeyID,
		OrganizationUUID:  orgUUID,
		WorkspaceUUID:     wsUUID,
		SessionUUID:       sessionUUID,
		SessionExternalID: sessionID,
		EventType:         "user.message",
		Payload:           msgKeyPayload,
		CreatedAt:         createdAt.Add(time.Millisecond),
	}}, nil, &inputReq, nil, nil)
	if err != nil || len(changes2.Events) == 0 {
		t.Fatalf("commit user.message with key: %+v %v", changes2, err)
	}
	if _, err := sqlDB.ExecContext(t.Context(), `UPDATE session_input_requests SET created_at = $1 WHERE session_uuid = $2 AND request_key = $3`, createdAt, sessionUUID, inputReq.Key); err != nil {
		t.Fatal(err)
	}

	var injectedFail atomic.Bool
	injectedFail.Store(true)
	initialDeliver := func(ctx context.Context, s db.Session, events []db.SessionEvent, batchIDs []string) error {
		if injectedFail.CompareAndSwap(true, false) {
			return errors.New("injected pre-jetstream crash")
		}
		return service.QueuePublicSessionEventsWithBatchMessages(ctx, s, events, batchIDs)
	}
	if err := initialDeliver(t.Context(), session, changes1.WorkerInputEvents(), []string{msgNoKeyID}); err == nil {
		t.Fatal("expected injected initial handoff failure")
	}

	select {
	case unexpected := <-sub.Messages():
		t.Fatalf("unexpected delivery before sweeper ran: %+v", unexpected)
	default:
	}

	idleBefore, err := store.AppendSessionEventsIfAbsent(t.Context(), wsUUID, sessionID, []db.SessionEvent{{
		UUID:        uuid.NewV4().String(),
		ExternalID:  "sevt_idle_blocked_" + uuid.NewV4().String(),
		EventType:   "session.status_idle",
		Payload:     json.RawMessage(`{"type":"session.status_idle","stop_reason":{"type":"end_turn"}}`),
		CreatedAt:   time.Now().UTC(),
		ProcessedAt: time.Now().UTC(),
	}})
	if err != nil || len(idleBefore.Events) != 0 {
		t.Fatalf("unprocessed user.message must block idle before recovery: %+v %v", idleBefore, err)
	}

	sweeper := NewWorkerInputOutboxWorker(service, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := sweeper.RunOnce(t.Context()); err != nil {
		t.Fatalf("outbox sweeper RunOnce error: %v", err)
	}

	deliveredIDs := make(map[string]struct{}, 2)
	for range 2 {
		select {
		case delivery := <-sub.Messages():
			var body struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(delivery.Envelope.Payload, &body); err != nil {
				t.Fatalf("decode delivered envelope: %v", err)
			}
			deliveredIDs[body.ID] = struct{}{}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for outbox sweeper delivery; got %v", deliveredIDs)
		}
	}
	if _, ok := deliveredIDs[msgNoKeyID]; !ok {
		t.Fatalf("sweeper missed message without idempotency key: %v", deliveredIDs)
	}
	if _, ok := deliveredIDs[msgKeyID]; !ok {
		t.Fatalf("sweeper missed message with idempotency key: %v", deliveredIDs)
	}

	reqChanges, found, err := store.FindSessionInputRequest(t.Context(), session, inputReq)
	if err != nil || !found || !reqChanges.InputHandoffCompleted {
		t.Fatalf("session_input_requests.handoff_completed not marked true: found=%t completed=%t err=%v", found, reqChanges.InputHandoffCompleted, err)
	}

	if err := sweeper.RunOnce(t.Context()); err != nil {
		t.Fatalf("second idempotent sweeper RunOnce error: %v", err)
	}
	select {
	case dup := <-sub.Messages():
		t.Fatalf("second sweeper tick produced duplicate message: %+v", dup)
	case <-time.After(100 * time.Millisecond):
	}

	codeSession, found, err := store.GetCodeSession(t.Context(), codeSessionID)
	if err != nil || !found {
		t.Fatalf("load code session: found=%t err=%v", found, err)
	}
	processed, err := store.ProcessSessionInputsForWorker(t.Context(), codeSession, 1, []string{msgNoKeyID, msgKeyID})
	if err != nil || len(processed) != 2 {
		t.Fatalf("ProcessSessionInputsForWorker = (%d, %v), want 2", len(processed), err)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	idleAfter, err := store.AppendSessionEventsIfAbsentForEpoch(
		t.Context(),
		wsUUID,
		sessionID,
		db.SessionWorkerEpochFence{CodeSessionExternalID: codeSessionID, WorkerEpoch: 1},
		[]db.SessionEvent{{
			UUID:        uuid.NewV4().String(),
			ExternalID:  "sevt_idle_converged_" + uuid.NewV4().String(),
			EventType:   "session.status_idle",
			Payload:     json.RawMessage(`{"type":"session.status_idle","stop_reason":{"type":"end_turn"}}`),
			CreatedAt:   now,
			ProcessedAt: now,
		}},
	)
	if err != nil || len(idleAfter.Events) == 0 {
		t.Fatalf("session failed to converge to idle after outbox recovery: %+v %v", idleAfter, err)
	}
	finalSession, found, err := store.GetSession(t.Context(), wsUUID, sessionID)
	if err != nil || !found || finalSession.Status != "idle" {
		t.Fatalf("final session status = %q (found=%t err=%v), want idle", finalSession.Status, found, err)
	}
}
