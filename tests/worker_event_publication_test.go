//go:build integration || e2e || e2b_integration

package tests

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
	"github.com/superduck-ai/open-managed-agents/internal/sessions"
	"github.com/superduck-ai/open-managed-agents/internal/workerevents"
)

type failingPubAckBroker struct {
	*workerevents.MemoryBroker
	mu              sync.Mutex
	failBeforeWrite bool
	failNext        bool
	published       chan struct{}
	release         <-chan struct{}
}

func (b *failingPubAckBroker) Publish(ctx context.Context, messageID string, envelope workerevents.EnvelopeV1) error {
	b.mu.Lock()
	if b.failBeforeWrite {
		b.failBeforeWrite = false
		b.mu.Unlock()
		return errors.New("injected pre-write broker failure")
	}
	b.mu.Unlock()
	if err := b.MemoryBroker.Publish(ctx, messageID, envelope); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failNext {
		b.failNext = false
		return errors.New("injected ambiguous PubAck failure")
	}
	if b.published != nil {
		close(b.published)
		select {
		case <-b.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func TestDirectWorkerEventPublicationRetriesWithStableMessageID(t *testing.T) {
	app := newTestAppWithStore(t, nil, newFakeStore("direct-worker-event-publication-bucket"))
	defer app.close()

	suffix := strings.ReplaceAll(time.Now().UTC().Format("150405.000000000"), ".", "")
	agent := createAgent(t, app, `{"model":"claude-opus-4-6","name":"direct-publication-`+suffix+`"}`)
	defer cleanupAgentRows(t, app.pool, agent.ID)
	environment := createEnvironment(t, app, `{"name":"direct-publication-`+suffix+`"}`)
	defer cleanupEnvironmentRows(t, app.pool, environment.ID)
	session := createSession(t, app, `{"agent":`+quoteJSON(agent.ID)+`,"environment_id":`+quoteJSON(environment.ID)+`}`)
	defer deleteSession(t, app, session.ID)
	codeSessionID := launchLocalCodeSession(t, app, session.ID)
	codeSession, err := getCodeSession(app, context.Background(), codeSessionID)
	if err != nil {
		t.Fatal(err)
	}

	broker := &failingPubAckBroker{MemoryBroker: workerevents.NewMemory(), failNext: true}
	service := newCodeSessionService(app, broker, nil)
	payload := json.RawMessage(`{"type":"user","uuid":"direct-retry-` + suffix + `","content":"retry me"}`)
	if err := service.QueueRawPublicSessionEvents(context.Background(), codeSession, []json.RawMessage{payload}); !errors.Is(err, codesessions.ErrWorkerEventUnavailable) {
		t.Fatalf("first publication error = %v, want %v", err, codesessions.ErrWorkerEventUnavailable)
	}
	if err := service.QueueRawPublicSessionEvents(context.Background(), codeSession, []json.RawMessage{payload}); err != nil {
		t.Fatalf("retry publication: %v", err)
	}
	pending := broker.Pending(codeSessionID)
	if len(pending) != 1 {
		t.Fatalf("pending events = %d, want one deduplicated event", len(pending))
	}
	if pending[0].SequenceNum <= 0 || pending[0].PayloadEventID != "direct-retry-"+suffix {
		t.Fatalf("pending event = %#v", pending[0])
	}
}

func TestActivationWaitsForEveryJetStreamPubAck(t *testing.T) {
	app := newTestAppWithStore(t, nil, newFakeStore("activation-puback-bucket"))
	defer app.close()

	suffix := strings.ReplaceAll(time.Now().UTC().Format("150405.000000000"), ".", "")
	agent := createAgent(t, app, `{"model":"claude-opus-4-6","name":"activation-puback-`+suffix+`"}`)
	defer cleanupAgentRows(t, app.pool, agent.ID)
	environment := createEnvironment(t, app, `{"name":"activation-puback-`+suffix+`"}`)
	defer cleanupEnvironmentRows(t, app.pool, environment.ID)
	session := createSession(t, app, `{"agent":`+quoteJSON(agent.ID)+`,"environment_id":`+quoteJSON(environment.ID)+`}`)
	defer deleteSession(t, app, session.ID)
	codeSessionID := launchLocalCodeSession(t, app, session.ID)
	if _, err := app.pool.Exec(context.Background(), `update code_sessions set status = 'initializing' where external_id = $1`, codeSessionID); err != nil {
		t.Fatal(err)
	}
	codeSession, err := getCodeSession(app, context.Background(), codeSessionID)
	if err != nil {
		t.Fatal(err)
	}

	broker := &failingPubAckBroker{MemoryBroker: workerevents.NewMemory(), failNext: true}
	service := newCodeSessionService(app, broker, nil)
	if err := service.ActivateManagedAgentCodeSession(context.Background(), codeSession); !errors.Is(err, codesessions.ErrWorkerEventUnavailable) {
		t.Fatalf("activation error = %v, want %v", err, codesessions.ErrWorkerEventUnavailable)
	}
	afterFailure, err := getCodeSession(app, context.Background(), codeSessionID)
	if err != nil {
		t.Fatal(err)
	}
	if afterFailure.Status != "initializing" {
		t.Fatalf("status after failed PubAck = %q, want initializing", afterFailure.Status)
	}
	if err := service.ActivateManagedAgentCodeSession(context.Background(), afterFailure); err != nil {
		t.Fatalf("retry activation: %v", err)
	}
	afterRetry, err := getCodeSession(app, context.Background(), codeSessionID)
	if err != nil {
		t.Fatal(err)
	}
	if afterRetry.Status != "active" {
		t.Fatalf("status after acknowledged retry = %q, want active", afterRetry.Status)
	}
	if pending := broker.Pending(codeSessionID); len(pending) != 1 {
		t.Fatalf("startup events after retry = %d, want one deduplicated initialize", len(pending))
	}
}

func TestActivationDoesNotHoldCodeSessionRowLockDuringJetStreamPublish(t *testing.T) {
	app := newTestAppWithStore(t, nil, newFakeStore("activation-nonlocking-bucket"))
	defer app.close()

	suffix := strings.ReplaceAll(time.Now().UTC().Format("150405.000000000"), ".", "")
	agent := createAgent(t, app, `{"model":"claude-opus-4-6","name":"activation-nonlocking-`+suffix+`"}`)
	defer cleanupAgentRows(t, app.pool, agent.ID)
	environment := createEnvironment(t, app, `{"name":"activation-nonlocking-`+suffix+`"}`)
	defer cleanupEnvironmentRows(t, app.pool, environment.ID)
	session := createSession(t, app, `{"agent":`+quoteJSON(agent.ID)+`,"environment_id":`+quoteJSON(environment.ID)+`}`)
	defer deleteSession(t, app, session.ID)
	codeSessionID := launchLocalCodeSession(t, app, session.ID)
	if _, err := app.pool.Exec(context.Background(), `update code_sessions set status = 'initializing' where external_id = $1`, codeSessionID); err != nil {
		t.Fatal(err)
	}
	codeSession, err := getCodeSession(app, context.Background(), codeSessionID)
	if err != nil {
		t.Fatal(err)
	}

	release := make(chan struct{})
	broker := &failingPubAckBroker{
		MemoryBroker: workerevents.NewMemory(),
		published:    make(chan struct{}),
		release:      release,
	}
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	service := newCodeSessionService(app, broker, nil)
	done := make(chan error, 1)
	go func() {
		done <- service.ActivateManagedAgentCodeSession(context.Background(), codeSession)
	}()
	<-broker.published

	tx, err := app.pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var lockedID string
	if err := tx.QueryRow(context.Background(), `SELECT external_id FROM code_sessions WHERE external_id = $1 FOR UPDATE NOWAIT`, codeSessionID).Scan(&lockedID); err != nil {
		_ = tx.Rollback(context.Background())
		t.Fatalf("code_sessions row lock must not be held during activation JetStream publish: %v", err)
	}
	if err := tx.Rollback(context.Background()); err != nil {
		t.Fatal(err)
	}

	close(release)
	if err := <-done; err != nil {
		t.Fatalf("ActivateManagedAgentCodeSession: %v", err)
	}
	activated, err := getCodeSession(app, context.Background(), codeSessionID)
	if err != nil || activated.Status != "active" {
		t.Fatalf("activated status = %q err=%v, want active", activated.Status, err)
	}
}

func TestExpiredJetStreamEventTerminatesCodeSessionAndPurgesSubject(t *testing.T) {
	app := newTestAppWithStore(t, nil, newFakeStore("worker-event-expiry-bucket"))
	defer app.close()

	suffix := strings.ReplaceAll(time.Now().UTC().Format("150405.000000000"), ".", "")
	agent := createAgent(t, app, `{"model":"claude-opus-4-6","name":"worker-event-expiry-`+suffix+`"}`)
	defer cleanupAgentRows(t, app.pool, agent.ID)
	environment := createEnvironment(t, app, `{"name":"worker-event-expiry-`+suffix+`"}`)
	defer cleanupEnvironmentRows(t, app.pool, environment.ID)
	session := createSession(t, app, `{"agent":`+quoteJSON(agent.ID)+`,"environment_id":`+quoteJSON(environment.ID)+`}`)
	defer deleteSession(t, app, session.ID)
	codeSessionID := launchLocalCodeSession(t, app, session.ID)
	expired := workerevents.EventEnvelope(
		codeSessionID,
		"csev_expired_"+suffix,
		"payload_expired_"+suffix,
		"user",
		"",
		json.RawMessage(`{"type":"user"}`),
		time.Now().UTC().Add(-time.Second),
	)
	if err := app.workerEvents.Publish(context.Background(), expired.EventID, expired); err != nil {
		t.Fatal(err)
	}
	if err := codesessions.NewWorkerEventExpiryWorker(newCodeSessionService(app, nil, nil), nil).RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	terminated, err := getCodeSession(app, context.Background(), codeSessionID)
	if err != nil {
		t.Fatal(err)
	}
	if terminated.Status != "terminated" {
		t.Fatalf("Code Session status = %q, want terminated", terminated.Status)
	}
	if pending := app.workerEvents.Pending(codeSessionID); len(pending) != 0 {
		t.Fatalf("terminated Code Session still has %d JetStream messages", len(pending))
	}
}

func TestToolResponsePublicationClearsPendingOnlyAfterSuccess(t *testing.T) {
	app := newPayloadIntegrationApp(t, newFakeStore("tool-response-publication"))
	worker, epoch := newPayloadIntegrationSessionWithAgent(t, app, bashAskAgentBody)
	putCodeSessionWorkerState(t, app, worker.ExternalID, `{"worker_epoch":`+epoch+`,"worker_status":"running"}`)
	postCodeSessionWorkerEvents(t, app, worker.ExternalID, internalPayloadRequest(epoch,
		`{"type":"control_request","uuid":"approval","request_id":"approval-request","request":{"subtype":"can_use_tool","tool_name":"Bash","tool_use_id":"tool-approval","input":{}}}`))
	tool := listSessionEvents(t, app, worker.SessionExternalID, "types[]=agent.tool_use", defaultTestKey)
	toolID := sessionEventStringField(t, tool.Data[0], "id")
	session, found, err := app.db.GetSession(t.Context(), worker.WorkspaceUUID, worker.SessionExternalID)
	if err != nil || !found {
		t.Fatalf("session: %v", err)
	}
	// Include a legacy duplicate: clearing the keyed entry must not revive it.
	worker, _, err = app.db.GetCodeSession(t.Context(), worker.ExternalID)
	if err != nil {
		t.Fatal(err)
	}
	var metadata map[string]json.RawMessage
	if err := json.Unmarshal(worker.WorkerExternalMetadata, &metadata); err != nil {
		t.Fatal(err)
	}
	metadata["managed_agent_tool_permission_request"] = metadata["managed_agent_tool_permission_request:"+toolID]
	raw, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.db.UpdateCodeSessionWorkerState(t.Context(), worker.ExternalID, db.UpdateCodeSessionWorkerStateInput{WorkerEpoch: worker.CurrentWorkerEpoch, ExternalMetadataSet: true, ExternalMetadata: raw}); err != nil {
		t.Fatal(err)
	}
	event := db.SessionEvent{ExternalID: "sevt_confirmation", EventType: "user.tool_confirmation", Payload: json.RawMessage(`{"type":"user.tool_confirmation","tool_use_id":` + quoteJSON(toolID) + `,"result":"allow"}`)}
	broker := &failingPubAckBroker{MemoryBroker: workerevents.NewMemory(), failNext: true}
	service := newCodeSessionService(app, broker, nil)
	if err := service.QueuePublicSessionEvents(t.Context(), session, []db.SessionEvent{event}); err == nil {
		t.Fatal("expected failed publish")
	}
	current, _, err := app.db.GetCodeSession(t.Context(), worker.ExternalID)
	if err != nil || !strings.Contains(string(current.WorkerExternalMetadata), toolID) {
		t.Fatal("failed publish lost request")
	}
	broker.published = make(chan struct{})
	release := make(chan struct{})
	broker.release = release
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	published := make(chan error, 1)
	go func() { published <- service.QueuePublicSessionEvents(t.Context(), session, []db.SessionEvent{event}) }()
	<-broker.published
	tx, err := app.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var lockedID string
	if err := tx.QueryRow(t.Context(), `SELECT external_id FROM code_sessions WHERE external_id = $1 FOR UPDATE NOWAIT`, worker.ExternalID).Scan(&lockedID); err != nil {
		_ = tx.Rollback(t.Context())
		t.Fatalf("code_sessions row lock must not be held during JetStream publish: %v", err)
	}
	if err := tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	response := doCodeSessionWorkerRequestWithMethod(t, app, http.MethodPut, worker.ExternalID, "", `{"worker_epoch":`+epoch+`,"worker_status":"running"}`)
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("running report during in-flight publish: %d %s", response.StatusCode, readAll(t, response.Body))
	}
	close(release)
	if err := <-published; err != nil {
		t.Fatal(err)
	}

	current, _, err = app.db.GetCodeSession(t.Context(), worker.ExternalID)
	if err != nil || strings.Contains(string(current.WorkerExternalMetadata), toolID) {
		t.Fatal("successful publication retained pending request")
	}
	if status := retrieveSession(t, app, worker.SessionExternalID, defaultTestKey).Status; status != "running" {
		t.Fatalf("resume lost: %s", status)
	}
	if len(broker.Pending(worker.ExternalID)) != 1 {
		t.Fatal("retry duplicated response")
	}
}

func TestToolResponseWorkerRotationAndSettlementRaces(t *testing.T) {
	t.Run("unchanged pending request survives worker epoch rotation during upload", func(t *testing.T) {
		objects := &payloadFaultStore{fakeStore: newFakeStore("tool-response-epoch")}
		app := newPayloadIntegrationApp(t, objects)
		worker, epoch := newPayloadIntegrationSessionWithAgent(t, app, bashAskAgentBody)
		postCodeSessionWorkerEvents(t, app, worker.ExternalID, internalPayloadRequest(epoch,
			`{"type":"control_request","uuid":"approval","request_id":"approval-request","request":{"subtype":"can_use_tool","tool_name":"Bash","tool_use_id":"tool-approval","input":{"command":`+quoteJSON(strings.Repeat("x", 40000))+`}}}`))
		tool := listSessionEvents(t, app, worker.SessionExternalID, "types[]=agent.tool_use", defaultTestKey)
		toolID := sessionEventStringField(t, tool.Data[0], "id")
		session, found, err := app.db.GetSession(t.Context(), worker.WorkspaceUUID, worker.SessionExternalID)
		if err != nil || !found {
			t.Fatalf("session: %v", err)
		}
		objects.afterUpload = func(string) error {
			objects.afterUpload = nil
			registerCodeSessionWorker(t, app, worker.ExternalID)
			return nil
		}
		event := db.SessionEvent{ExternalID: "sevt_confirmation", EventType: "user.tool_confirmation", Payload: json.RawMessage(`{"type":"user.tool_confirmation","tool_use_id":` + quoteJSON(toolID) + `,"result":"allow"}`)}
		broker := workerevents.NewMemory()
		service := newCodeSessionService(app, broker, nil)
		if err := service.QueuePublicSessionEvents(t.Context(), session, []db.SessionEvent{event}); err != nil {
			t.Fatalf("unchanged request across rotation failed: %v", err)
		}
		current, _, err := app.db.GetCodeSession(t.Context(), worker.ExternalID)
		if err != nil || strings.Contains(string(current.WorkerExternalMetadata), toolID) {
			t.Fatal("successful handoff retained pending request")
		}
		if len(broker.Pending(worker.ExternalID)) != 1 {
			t.Fatalf("pending publications = %d want 1", len(broker.Pending(worker.ExternalID)))
		}
	})

	t.Run("replaced pending request during upload is rejected without clearing replacement", func(t *testing.T) {
		objects := &payloadFaultStore{fakeStore: newFakeStore("tool-response-replaced")}
		app := newPayloadIntegrationApp(t, objects)
		worker, epoch := newPayloadIntegrationSessionWithAgent(t, app, bashAskAgentBody)
		postCodeSessionWorkerEvents(t, app, worker.ExternalID, internalPayloadRequest(epoch,
			`{"type":"control_request","uuid":"approval","request_id":"approval-request-1","request":{"subtype":"can_use_tool","tool_name":"Bash","tool_use_id":"tool-approval","input":{"command":`+quoteJSON(strings.Repeat("x", 40000))+`}}}`))
		tool := listSessionEvents(t, app, worker.SessionExternalID, "types[]=agent.tool_use", defaultTestKey)
		toolID := sessionEventStringField(t, tool.Data[0], "id")
		session, found, err := app.db.GetSession(t.Context(), worker.WorkspaceUUID, worker.SessionExternalID)
		if err != nil || !found {
			t.Fatalf("session: %v", err)
		}
		objects.afterUpload = func(string) error {
			objects.afterUpload = nil
			nextEpoch := registerCodeSessionWorker(t, app, worker.ExternalID)
			postCodeSessionWorkerEvents(t, app, worker.ExternalID, internalPayloadRequest(nextEpoch,
				`{"type":"control_request","uuid":"approval-2","request_id":"approval-request-2","request":{"subtype":"can_use_tool","tool_name":"Bash","tool_use_id":"tool-approval","input":{"command":"echo replaced"}}}`))
			return nil
		}
		event := db.SessionEvent{ExternalID: "sevt_confirmation_replaced", EventType: "user.tool_confirmation", Payload: json.RawMessage(`{"type":"user.tool_confirmation","tool_use_id":` + quoteJSON(toolID) + `,"result":"allow"}`)}
		broker := workerevents.NewMemory()
		service := newCodeSessionService(app, broker, nil)
		if err := service.QueuePublicSessionEvents(t.Context(), session, []db.SessionEvent{event}); !errors.Is(err, db.ErrSessionToolUseNotPending) {
			t.Fatalf("replaced request error = %v want ErrSessionToolUseNotPending", err)
		}
		current, _, err := app.db.GetCodeSession(t.Context(), worker.ExternalID)
		if err != nil || !strings.Contains(string(current.WorkerExternalMetadata), "approval-request-2") {
			t.Fatal("replaced pending request was cleared")
		}
		if len(broker.Pending(worker.ExternalID)) != 0 {
			t.Fatalf("pending publications = %d want 0", len(broker.Pending(worker.ExternalID)))
		}
	})

	t.Run("already settled saved answer before publishControlResponse succeeds idempotently with MaxOpenConns=1", func(t *testing.T) {
		objects := &payloadFaultStore{fakeStore: newFakeStore("tool-response-settled")}
		app := newPayloadIntegrationApp(t, objects)
		worker, epoch := newPayloadIntegrationSessionWithAgent(t, app, bashAskAgentBody)
		postCodeSessionWorkerEvents(t, app, worker.ExternalID, internalPayloadRequest(epoch,
			`{"type":"control_request","uuid":"approval","request_id":"approval-request-settled","request":{"subtype":"can_use_tool","tool_name":"Bash","tool_use_id":"tool-approval","input":{"command":`+quoteJSON(strings.Repeat("x", 40000))+`}}}`))
		tool := listSessionEvents(t, app, worker.SessionExternalID, "types[]=agent.tool_use", defaultTestKey)
		toolID := sessionEventStringField(t, tool.Data[0], "id")
		session, found, err := app.db.GetSession(t.Context(), worker.WorkspaceUUID, worker.SessionExternalID)
		if err != nil || !found {
			t.Fatalf("session: %v", err)
		}
		changes, err := app.db.AppendSessionEvents(t.Context(), session.WorkspaceUUID, session.ExternalID, []db.SessionEvent{{
			UUID:       uuid.NewV4().String(),
			ExternalID: "sevt_saved_confirmation",
			EventType:  "user.tool_confirmation",
			ToolUseID:  &toolID,
			Payload:    json.RawMessage(`{"id":"sevt_saved_confirmation","type":"user.tool_confirmation","tool_use_id":` + quoteJSON(toolID) + `,"result":"allow"}`),
			CreatedAt:  time.Now().UTC(),
		}}, nil)
		if err != nil || len(changes.Events) == 0 {
			t.Fatalf("append confirmation: %v", err)
		}
		objects.afterUpload = func(string) error {
			objects.afterUpload = nil
			if _, err := app.db.AppendSessionEvents(t.Context(), session.WorkspaceUUID, session.ExternalID, []db.SessionEvent{{
				UUID:       uuid.NewV4().String(),
				ExternalID: "sevt_settled_result",
				EventType:  "agent.tool_result",
				ToolUseID:  &toolID,
				Payload:    json.RawMessage(`{"id":"sevt_settled_result","type":"agent.tool_result","tool_use_id":` + quoteJSON(toolID) + `}`),
				CreatedAt:  time.Now().UTC(),
			}}, nil); err != nil {
				return err
			}
			app.db.SQLDB().SetMaxOpenConns(1)
			return nil
		}
		broker := workerevents.NewMemory()
		service := newCodeSessionService(app, broker, nil)
		if err := service.QueuePublicSessionEvents(t.Context(), session, changes.Events); err != nil {
			t.Fatalf("already-settled saved answer returned error: %v", err)
		}
		if len(broker.Pending(worker.ExternalID)) != 0 {
			t.Fatalf("pending publications = %d want 0", len(broker.Pending(worker.ExternalID)))
		}
	})

	t.Run("HasSettledToolControlInput rejects unknown user.tool_result and unrelated sibling thread idle", func(t *testing.T) {
		objects := &payloadFaultStore{fakeStore: newFakeStore("settled-negative")}
		app := newPayloadIntegrationApp(t, objects)
		worker, epoch := newPayloadIntegrationSessionWithAgent(t, app, bashAskAgentBody)
		postCodeSessionWorkerEvents(t, app, worker.ExternalID, internalPayloadRequest(epoch,
			`{"type":"control_request","uuid":"approval","request_id":"approval-request-neg","request":{"subtype":"can_use_tool","tool_name":"Bash","tool_use_id":"tool-neg","input":{"command":"echo hi"}}}`))
		tool := listSessionEvents(t, app, worker.SessionExternalID, "types[]=agent.tool_use", defaultTestKey)
		toolID := sessionEventStringField(t, tool.Data[0], "id")
		session, found, err := app.db.GetSession(t.Context(), worker.WorkspaceUUID, worker.SessionExternalID)
		if err != nil || !found {
			t.Fatalf("session: %v", err)
		}
		unknownRef := "sevt_nonexistent_tool"
		now := time.Now().UTC()
		if _, err := app.db.SQLDB().ExecContext(t.Context(), `UPDATE code_sessions SET worker_status = 'requires_action' WHERE external_id = $1`, worker.ExternalID); err != nil {
			t.Fatalf("set requires_action: %v", err)
		}
		if _, err := app.db.AppendSessionEvents(t.Context(), session.WorkspaceUUID, session.ExternalID, []db.SessionEvent{{
			UUID:        uuid.NewV4().String(),
			ExternalID:  "sevt_unknown_tool_result",
			EventType:   "user.tool_result",
			ToolUseID:   &unknownRef,
			Payload:     json.RawMessage(`{"id":"sevt_unknown_tool_result","type":"user.tool_result","tool_use_id":"sevt_nonexistent_tool","content":[{"type":"text","text":"x"}]}`),
			ProcessedAt: now,
			CreatedAt:   now,
		}}, nil); err != nil {
			t.Fatalf("append unknown user.tool_result: %v", err)
		}
		settledUnknown, err := app.db.HasSettledToolControlInput(t.Context(), session.WorkspaceUUID, session.UUID, "sevt_unknown_tool_result", unknownRef, "", "")
		if err != nil || settledUnknown {
			t.Fatalf("unknown user.tool_result settled = (%t, %v), want (false, nil)", settledUnknown, err)
		}

		if _, err := app.db.AppendSessionEvents(t.Context(), session.WorkspaceUUID, session.ExternalID, []db.SessionEvent{{
			UUID:       uuid.NewV4().String(),
			ExternalID: "sevt_unsettled_confirm",
			EventType:  "user.tool_confirmation",
			ToolUseID:  &toolID,
			Payload:    json.RawMessage(`{"id":"sevt_unsettled_confirm","type":"user.tool_confirmation","tool_use_id":` + quoteJSON(toolID) + `,"result":"allow"}`),
			CreatedAt:  now,
		}}, nil); err != nil {
			t.Fatalf("append confirmation: %v", err)
		}
		siblingID := "sthr_unrelated_sibling"
		if _, err := app.db.SQLDB().ExecContext(t.Context(), `
			INSERT INTO session_threads (uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, agent_snapshot, status)
			VALUES ($1, $2, $3, $4, $5, $6, '{}', 'idle')`,
			uuid.NewV4().String(), siblingID, session.OrganizationUUID, session.WorkspaceUUID, session.UUID, session.ExternalID,
		); err != nil {
			t.Fatalf("insert sibling thread: %v", err)
		}
		if _, err := app.db.SQLDB().ExecContext(t.Context(), `
			INSERT INTO session_events (uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, event_type, payload, created_at)
			VALUES ($1, 'sevt_sibling_idle', $2, $3, $4, $5, 'session.thread_status_idle', jsonb_build_object('session_thread_id', $6::text, 'stop_reason', jsonb_build_object('type', 'end_turn')), NOW())`,
			uuid.NewV4().String(), session.OrganizationUUID, session.WorkspaceUUID, session.UUID, session.ExternalID, siblingID,
		); err != nil {
			t.Fatalf("insert sibling idle: %v", err)
		}
		settledSibling, err := app.db.HasSettledToolControlInput(t.Context(), session.WorkspaceUUID, session.UUID, "sevt_unsettled_confirm", toolID, "", "")
		if err != nil || settledSibling {
			t.Fatalf("unrelated sibling idle settled = (%t, %v), want (false, nil)", settledSibling, err)
		}
	})

	t.Run("child tool settlement below and above 32 KiB offload limit works via both IDs", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			callBytes   int
			resultBytes int
			useChild    bool
			earlySettle bool
			omitThread  bool
		}{
			{name: "early_inline_primary_id_omitted_thread", callBytes: 1024, resultBytes: 1024, useChild: false, earlySettle: true, omitThread: true},
			{name: "early_inline_child_history_id_omitted_thread", callBytes: 1024, resultBytes: 1024, useChild: true, earlySettle: true, omitThread: true},
			{name: "early_offloaded_primary_id_omitted_thread", callBytes: 40000, resultBytes: 40000, useChild: false, earlySettle: true, omitThread: true},
			{name: "early_offloaded_child_history_id_omitted_thread", callBytes: 40000, resultBytes: 40000, useChild: true, earlySettle: true, omitThread: true},
			{name: "race_inline_result_primary_id", callBytes: 40000, resultBytes: 1024, useChild: false, earlySettle: false, omitThread: false},
			{name: "race_offloaded_result_child_history_id", callBytes: 40000, resultBytes: 40000, useChild: true, earlySettle: false, omitThread: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				objects := &payloadFaultStore{fakeStore: newFakeStore("child-offload-" + tc.name)}
				app := newPayloadIntegrationApp(t, objects)
				worker, epoch := newPayloadIntegrationSessionWithAgent(t, app, bashAskAgentBody)
				session, found, err := app.db.GetSession(t.Context(), worker.WorkspaceUUID, worker.SessionExternalID)
				if err != nil || !found {
					t.Fatalf("session: %v", err)
				}
				childID := "sthr_child_" + tc.name
				primaryRow, primaryFound, err := app.db.GetPrimarySessionThread(t.Context(), session.WorkspaceUUID, session.ExternalID)
				if err != nil || !primaryFound {
					t.Fatalf("primary thread: found=%t err=%v", primaryFound, err)
				}
				if _, err := app.db.SQLDB().ExecContext(t.Context(), `
					INSERT INTO session_threads (uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, parent_thread_uuid, agent_snapshot, status)
					VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'running')`,
					uuid.NewV4().String(), childID, session.OrganizationUUID, session.WorkspaceUUID, session.UUID, session.ExternalID, primaryRow.UUID, primaryRow.AgentSnapshot,
				); err != nil {
					t.Fatalf("insert child thread: %v", err)
				}
				postCodeSessionWorkerEvents(t, app, worker.ExternalID, internalPayloadRequest(epoch,
					`{"type":"control_request","uuid":"child-approval","request_id":"child-req","session_thread_id":`+quoteJSON(childID)+`,"request":{"subtype":"can_use_tool","tool_name":"Bash","tool_use_id":"child-call-1","input":{"command":`+quoteJSON(strings.Repeat("x", tc.callBytes))+`}}}`))
				childHistoryID := maevents.ToolUseEventID(worker.ExternalID, "child-call-1", childID)
				currentWorker, _, err := app.db.GetCodeSession(t.Context(), worker.ExternalID)
				if err != nil {
					t.Fatalf("get code session: %v", err)
				}
				primaryCopyID, err := maevents.ResolvePendingToolEventID(currentWorker.WorkerExternalMetadata, worker.ExternalID, primaryRow.ExternalID, childID, childHistoryID)
				if err != nil || primaryCopyID == "" {
					t.Fatalf("resolve primary copy ID = %q err=%v", primaryCopyID, err)
				}
				answerRef := primaryCopyID
				if tc.useChild {
					answerRef = childHistoryID
				}
				var threadExt *string
				confirmPayload := `{"id":` + quoteJSON("sevt_child_confirm_"+tc.name) + `,"type":"user.tool_confirmation","tool_use_id":` + quoteJSON(answerRef) + `,"result":"allow"}`
				if !tc.omitThread {
					threadExt = &childID
					confirmPayload = `{"id":` + quoteJSON("sevt_child_confirm_"+tc.name) + `,"type":"user.tool_confirmation","session_thread_id":` + quoteJSON(childID) + `,"tool_use_id":` + quoteJSON(answerRef) + `,"result":"allow"}`
				}
				changes, err := app.db.AppendSessionEvents(t.Context(), session.WorkspaceUUID, session.ExternalID, []db.SessionEvent{{
					UUID:             uuid.NewV4().String(),
					ExternalID:       "sevt_child_confirm_" + tc.name,
					EventType:        "user.tool_confirmation",
					ThreadExternalID: threadExt,
					ToolUseID:        &answerRef,
					Payload:          json.RawMessage(confirmPayload),
					CreatedAt:        time.Now().UTC(),
				}}, nil)
				if err != nil || len(changes.Events) == 0 {
					t.Fatalf("append child confirmation: %v", err)
				}
				settleChild := func() {
					postCodeSessionWorkerEvents(t, app, worker.ExternalID, internalPayloadRequest(epoch,
						`{"type":"user","uuid":"child-res","session_thread_id":`+quoteJSON(childID)+`,"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"child-call-1","content":`+quoteJSON(strings.Repeat("y", tc.resultBytes))+`}]}}`))
					settledWorker, _, getErr := app.db.GetCodeSession(t.Context(), worker.ExternalID)
					if getErr != nil {
						t.Fatalf("get code session after settle: %v", getErr)
					}
					if strings.Contains(string(settledWorker.WorkerExternalMetadata), primaryCopyID) {
						t.Fatalf("pending key %s still present after child tool_result (%d bytes)", primaryCopyID, tc.resultBytes)
					}
				}
				hookTriggered := false
				if tc.earlySettle {
					settleChild()
				} else {
					objects.afterUpload = func(string) error {
						objects.afterUpload = nil
						hookTriggered = true
						settleChild()
						return nil
					}
				}
				broker := workerevents.NewMemory()
				service := newCodeSessionService(app, broker, nil)
				if err := service.QueuePublicSessionEvents(t.Context(), session, changes.Events); err != nil {
					t.Fatalf("settled child confirmation (%s) failed: %v", tc.name, err)
				}
				if !tc.earlySettle && !hookTriggered {
					t.Fatalf("mid-handoff settlement hook did not fire for %s", tc.name)
				}
				if len(broker.Pending(worker.ExternalID)) != 0 {
					t.Fatalf("settled child confirmation (%s) published %d broker messages want 0", tc.name, len(broker.Pending(worker.ExternalID)))
				}
			})
		}
	})

	t.Run("HTTP retry of [user.interrupt, user.tool_result, user.message B] delivers interrupt before B when unprocessed and skips when B started", func(t *testing.T) {
		objects := &payloadFaultStore{fakeStore: newFakeStore("interrupt-http-retry")}
		app := newPayloadIntegrationApp(t, objects)
		worker, _ := newPayloadIntegrationSessionWithAgent(t, app, bashAskAgentBody)
		session, found, err := app.db.GetSession(t.Context(), worker.WorkspaceUUID, worker.SessionExternalID)
		if err != nil || !found {
			t.Fatalf("session: %v", err)
		}
		broker := &failingPubAckBroker{MemoryBroker: workerevents.NewMemory()}
		handler := sessions.NewHandler(app.cfg, app.db, newCodeSessionService(app, broker, nil), nil, nil, app.vaultSecrets, nil)
		sendBody := func(key, payload string) *httptest.ResponseRecorder {
			ctx := auth.WithPrincipal(t.Context(), auth.Principal{
				CredentialType: auth.CredentialTypeAPIKey, WorkspaceUUID: worker.WorkspaceUUID, OrganizationUUID: worker.OrganizationUUID,
			})
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/"+session.ExternalID+"/events", strings.NewReader(payload))
			if key != "" {
				req.Header.Set("Idempotency-Key", key)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			return rec
		}
		if rec := sendBody("turn-a-key", `{"events":[{"type":"user.message","content":[{"type":"text","text":"turn A"}]}]}`); rec.Code != http.StatusOK {
			t.Fatalf("start turn A status=%d body=%s", rec.Code, rec.Body.String())
		}
		beforeRetryCount := len(broker.Pending(worker.ExternalID))
		broker.failBeforeWrite = true
		body := `{"events":[{"type":"user.interrupt"},{"type":"user.tool_result","tool_use_id":"sevt_split_tool","content":[{"type":"text","text":"ok"}]},{"type":"user.message","content":[{"type":"text","text":"turn B"}]}]}`
		first := sendBody("retry-batch-key", body)
		if first.Code == http.StatusOK {
			t.Fatalf("first handoff unexpectedly succeeded with injected broker error")
		}
		if got := len(broker.Pending(worker.ExternalID)); got != beforeRetryCount {
			t.Fatalf("failed first handoff wrote %d broker messages want 0", got-beforeRetryCount)
		}
		second := sendBody("retry-batch-key", body)
		if second.Code != http.StatusOK {
			t.Fatalf("retried [interrupt, tool_result, user.message] status=%d body=%s", second.Code, second.Body.String())
		}
		var sawInterrupt, sawUser bool
		var order []string
		for _, env := range broker.Pending(worker.ExternalID)[beforeRetryCount:] {
			if env.EventType == "control_request" && !sawInterrupt {
				sawInterrupt = true
				order = append(order, env.EventType)
			}
			if env.EventType == "user" && !sawUser {
				sawUser = true
				order = append(order, env.EventType)
			}
		}
		if len(order) != 2 || order[0] != "control_request" || order[1] != "user" {
			t.Fatalf("retried split batch order = %v want [control_request user]", order)
		}

		broker2 := workerevents.NewMemory()
		handler2 := sessions.NewHandler(app.cfg, app.db, newCodeSessionService(app, broker2, nil), nil, nil, app.vaultSecrets, nil)
		if _, err := app.db.SQLDB().ExecContext(t.Context(), `UPDATE session_events SET processed_at = NOW() WHERE workspace_uuid = $1 AND session_uuid = $2 AND event_type = 'user.message'`, session.WorkspaceUUID, session.UUID); err != nil {
			t.Fatalf("mark message B processed: %v", err)
		}
		if _, err := app.db.SQLDB().ExecContext(t.Context(), `UPDATE session_input_requests SET handoff_completed = false WHERE workspace_uuid = $1 AND session_uuid = $2 AND request_key = 'retry-batch-key'`, session.WorkspaceUUID, session.UUID); err != nil {
			t.Fatalf("reset handoff_completed: %v", err)
		}
		ctx2 := auth.WithPrincipal(t.Context(), auth.Principal{
			CredentialType: auth.CredentialTypeAPIKey, WorkspaceUUID: worker.WorkspaceUUID, OrganizationUUID: worker.OrganizationUUID,
		})
		req2 := httptest.NewRequestWithContext(ctx2, http.MethodPost, "/"+session.ExternalID+"/events", strings.NewReader(body))
		req2.Header.Set("Idempotency-Key", "retry-batch-key")
		rec2 := httptest.NewRecorder()
		handler2.ServeHTTP(rec2, req2)
		if rec2.Code != http.StatusOK {
			t.Fatalf("retry after B started status=%d body=%s", rec2.Code, rec2.Body.String())
		}
		for _, env := range broker2.Pending(worker.ExternalID) {
			if env.EventType == "control_request" {
				t.Fatalf("interrupt must be skipped once message B has started")
			}
		}
	})

	t.Run("same-batch interrupt followed by user.message delivers interrupt before message", func(t *testing.T) {
		objects := &payloadFaultStore{fakeStore: newFakeStore("interrupt-same-batch")}
		app := newPayloadIntegrationApp(t, objects)
		worker, _ := newPayloadIntegrationSessionWithAgent(t, app, bashAskAgentBody)
		session, found, err := app.db.GetSession(t.Context(), worker.WorkspaceUUID, worker.SessionExternalID)
		if err != nil || !found {
			t.Fatalf("session: %v", err)
		}
		now := time.Now().UTC()
		batchChanges, err := app.db.AppendSessionEvents(t.Context(), session.WorkspaceUUID, session.ExternalID, []db.SessionEvent{
			{
				UUID:       uuid.NewV4().String(),
				ExternalID: "sevt_batch_intr",
				EventType:  "user.interrupt",
				Payload:    json.RawMessage(`{"id":"sevt_batch_intr","type":"user.interrupt"}`),
				CreatedAt:  now,
			},
			{
				UUID:       uuid.NewV4().String(),
				ExternalID: "sevt_batch_msg_b",
				EventType:  "user.message",
				Payload:    json.RawMessage(`{"id":"sevt_batch_msg_b","type":"user.message","content":[{"type":"text","text":"turn B in same batch"}]}`),
				CreatedAt:  now,
			},
		}, nil)
		if err != nil {
			t.Fatalf("append same-batch interrupt + message: %v", err)
		}
		broker := workerevents.NewMemory()
		service := newCodeSessionService(app, broker, nil)
		if err := service.QueuePublicSessionEvents(t.Context(), session, batchChanges.Events); err != nil {
			t.Fatalf("same-batch interrupt + message failed: %v", err)
		}
		pending := broker.Pending(worker.ExternalID)
		if len(pending) != 2 {
			t.Fatalf("same-batch pending publications = %d want 2", len(pending))
		}
		if pending[0].EventType != "control_request" || pending[1].EventType != "user" {
			t.Fatalf("same-batch order = [%s, %s] want [control_request, user]", pending[0].EventType, pending[1].EventType)
		}
	})

	t.Run("superseded retried interrupt skips publication and wake", func(t *testing.T) {
		objects := &payloadFaultStore{fakeStore: newFakeStore("interrupt-superseded")}
		app := newPayloadIntegrationApp(t, objects)
		worker, _ := newPayloadIntegrationSessionWithAgent(t, app, bashAskAgentBody)
		session, found, err := app.db.GetSession(t.Context(), worker.WorkspaceUUID, worker.SessionExternalID)
		if err != nil || !found {
			t.Fatalf("session: %v", err)
		}
		intrChanges, err := app.db.AppendSessionEvents(t.Context(), session.WorkspaceUUID, session.ExternalID, []db.SessionEvent{{
			UUID:       uuid.NewV4().String(),
			ExternalID: "sevt_old_interrupt",
			EventType:  "user.interrupt",
			Payload:    json.RawMessage(`{"id":"sevt_old_interrupt","type":"user.interrupt"}`),
			CreatedAt:  time.Now().UTC(),
		}}, nil)
		if err != nil || len(intrChanges.Events) == 0 {
			t.Fatalf("append interrupt: %v", err)
		}
		if _, err := app.db.AppendSessionEvents(t.Context(), session.WorkspaceUUID, session.ExternalID, []db.SessionEvent{{
			UUID:       uuid.NewV4().String(),
			ExternalID: "sevt_turn_b_msg",
			EventType:  "user.message",
			Payload:    json.RawMessage(`{"id":"sevt_turn_b_msg","type":"user.message","content":[{"type":"text","text":"turn B"}]}`),
			CreatedAt:  time.Now().UTC(),
		}}, nil); err != nil {
			t.Fatalf("append turn B user.message: %v", err)
		}
		broker := workerevents.NewMemory()
		service := newCodeSessionService(app, broker, nil)
		if err := service.QueuePublicSessionEvents(t.Context(), session, intrChanges.Events); err != nil {
			t.Fatalf("superseded interrupt failed: %v", err)
		}
		if len(broker.Pending(worker.ExternalID)) != 0 {
			t.Fatalf("superseded interrupt published %d events want 0", len(broker.Pending(worker.ExternalID)))
		}
	})

	t.Run("automatic policy reply on stale worker epoch is still rejected", func(t *testing.T) {
		const bashAllowAgentBody = `{"model":"claude-opus-4-6","name":"bash-allow-fixture","tools":[{"type":"agent_toolset_20260401","configs":[{"name":"bash","permission_policy":{"type":"always_allow"}}]}]}`
		objects := &payloadFaultStore{fakeStore: newFakeStore("auto-policy-stale-epoch")}
		app := newPayloadIntegrationApp(t, objects)
		worker, epoch := newPayloadIntegrationSessionWithAgent(t, app, bashAllowAgentBody)
		objects.afterUpload = func(string) error {
			objects.afterUpload = nil
			registerCodeSessionWorker(t, app, worker.ExternalID)
			return nil
		}
		broker := workerevents.NewMemory()
		service := newCodeSessionService(app, broker, nil)
		epochNum, err := strconv.ParseInt(epoch, 10, 64)
		if err != nil {
			t.Fatalf("parse epoch %q: %v", epoch, err)
		}
		err = service.AppendWorkerEventForEpoch(t.Context(), codesessions.CodeSessionStreamRoute{
			CodeSessionID:     worker.ExternalID,
			WorkspaceUUID:     worker.WorkspaceUUID,
			SessionExternalID: worker.SessionExternalID,
		}, epochNum, json.RawMessage(`{"type":"control_request","uuid":"auto-approval","request_id":"auto-req","request":{"subtype":"can_use_tool","tool_name":"Bash","tool_use_id":"tool-auto","input":{"command":`+quoteJSON(strings.Repeat("x", 40000))+`}}}`))
		if !errors.Is(err, db.ErrWorkerEpochMismatch) {
			t.Fatalf("automatic policy reply on stale epoch error = %v want ErrWorkerEpochMismatch", err)
		}
		if len(broker.Pending(worker.ExternalID)) != 0 {
			t.Fatalf("stale automatic policy published %d events want 0", len(broker.Pending(worker.ExternalID)))
		}
	})
}
