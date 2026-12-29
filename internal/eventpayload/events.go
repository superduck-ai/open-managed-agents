package eventpayload

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"strings"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
	"golang.org/x/sync/errgroup"
)

func (s *Store) PreparePublic(ctx context.Context, organizationUUID, workspaceUUID string, events []db.SessionEvent) ([]db.SessionEvent, error) {
	prepared := append([]db.SessionEvent(nil), events...)
	for i := range prepared {
		event := &prepared[i]
		// Status facts are normalized and compared inside the DB transaction.
		// Keep their stop reasons inline instead of replacing them with a blob summary.
		_, sessionStatus := maevents.SessionStatus(event.EventType)
		_, threadStatus := maevents.ThreadStatus(event.EventType)
		if threadStatus || (sessionStatus && event.EventType != "session.deleted") {
			if len(event.Payload) > MaxBytes {
				return nil, errPayloadTooLarge
			}
			continue
		}
		summary, toolID, err := Summarize(event.Payload, event.EventType)
		if err != nil {
			return nil, err
		}
		event.ToolUseID = toolID
		event.Payload, event.PayloadBlobUUID, err = s.prepare(ctx, organizationUUID, workspaceUUID, event.Payload, summary)
		if err != nil {
			return nil, err
		}
		requestID, source, key, err := assistantEchoKey(events[i].Payload, event.EventType)
		if err != nil {
			return nil, err
		}
		if key != "" {
			var stored map[string]any
			if err := jsonv2.Unmarshal(event.Payload, &stored); err != nil {
				return nil, err
			}
			stored["model_request_start_id"] = requestID
			stored["_echo_source"] = source
			stored["_echo_key"] = key
			event.Payload, err = jsonv2.Marshal(stored)
			if err != nil {
				return nil, err
			}
		}
		if err := storeTraceContext(event); err != nil {
			return nil, err
		}
	}
	return prepared, nil
}

func (s *Store) RestorePublic(ctx context.Context, event db.SessionEvent) (db.SessionEvent, error) {
	if err := liftTraceContext(&event); err != nil {
		return db.SessionEvent{}, err
	}
	payload, err := s.restore(ctx, event.WorkspaceUUID, event.Payload, event.PayloadBlobUUID)
	if err != nil {
		return db.SessionEvent{}, err
	}
	return stripEchoFields(event, payload)
}

func stripEchoFields(event db.SessionEvent, payload []byte) (db.SessionEvent, error) {
	event.Payload = payload
	if len(event.Payload) > 0 && strings.Contains(string(event.Payload), `"_echo_key"`) {
		var stored map[string]any
		if err := jsonv2.Unmarshal(event.Payload, &stored); err != nil {
			return db.SessionEvent{}, err
		}
		delete(stored, "_echo_source")
		delete(stored, "_echo_key")
		var err error
		event.Payload, err = jsonv2.Marshal(stored)
		if err != nil {
			return db.SessionEvent{}, err
		}
	}
	return event, nil
}

func assistantEchoKey(raw json.RawMessage, eventType string) (requestID, source, key string, err error) {
	if eventType != "agent.message" && eventType != "agent.thinking" {
		return "", "", "", nil
	}
	var payload struct {
		RequestID string          `json:"model_request_start_id"`
		UUID      string          `json:"uuid"`
		Content   json.RawMessage `json:"content"`
	}
	if err := jsonv2.Unmarshal(raw, &payload); err != nil {
		return "", "", "", err
	}
	if !strings.HasPrefix(payload.RequestID, "sevt_") {
		return "", "", "", nil
	}
	source = "proxy"
	if payload.UUID != "" {
		source = "worker"
	}
	content := eventType
	if eventType == "agent.message" {
		var blocks []json.RawMessage
		if jsonv2.Unmarshal(payload.Content, &blocks) != nil || len(blocks) != 1 {
			return "", "", "", nil
		}
		var block struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if jsonv2.Unmarshal(blocks[0], &block) != nil {
			// Worker assistant content may contain a scalar string text block.
			if jsonv2.Unmarshal(blocks[0], &block.Text) != nil {
				return "", "", "", nil
			}
			block.Type = "text"
		}
		switch block.Type {
		case "text":
			content = "text\x00" + block.Text
		case "redacted":
			content = "redacted"
		default:
			return "", "", "", nil
		}
	}
	return payload.RequestID, source, fmt.Sprintf("%x", sha256.Sum256([]byte(content))), nil
}

const maxBlobHydrationConcurrency = 8

type blobKey struct {
	workspaceUUID string
	blobUUID      string
}

func (s *Store) RestorePublicPage(ctx context.Context, events []db.SessionEvent) ([]db.SessionEvent, error) {
	return s.restorePublicPageWithLoader(ctx, events, s.listEventPayloadBlobs)
}

func (s *Store) listEventPayloadBlobs(ctx context.Context, workspaceUUID string, blobUUIDs []string) (map[string]db.EventPayloadBlob, error) {
	return s.database.ListEventPayloadBlobs(ctx, workspaceUUID, blobUUIDs)
}

func (s *Store) restorePublicPageWithLoader(
	ctx context.Context,
	events []db.SessionEvent,
	loadBlobs func(context.Context, string, []string) (map[string]db.EventPayloadBlob, error),
) ([]db.SessionEvent, error) {
	restored := append([]db.SessionEvent(nil), events...)
	blobsByWorkspace := map[string][]string{}
	seenKeys := map[blobKey]int{}
	uniqueKeys := make([]blobKey, 0)
	for i := range restored {
		if restored[i].PayloadBlobUUID == nil {
			continue
		}
		key := blobKey{workspaceUUID: restored[i].WorkspaceUUID, blobUUID: *restored[i].PayloadBlobUUID}
		if _, exists := seenKeys[key]; exists {
			continue
		}
		seenKeys[key] = len(uniqueKeys)
		uniqueKeys = append(uniqueKeys, key)
		blobsByWorkspace[key.workspaceUUID] = append(blobsByWorkspace[key.workspaceUUID], key.blobUUID)
	}
	if len(uniqueKeys) == 0 {
		for i := range restored {
			if err := liftTraceContext(&restored[i]); err != nil {
				return nil, err
			}
			event, err := stripEchoFields(restored[i], restored[i].Payload)
			if err != nil {
				return nil, err
			}
			restored[i] = event
		}
		return restored, nil
	}
	if s.objects == nil {
		return nil, errStorageUnavailable
	}
	for i := range restored {
		if err := liftTraceContext(&restored[i]); err != nil {
			return nil, err
		}
	}
	resolvedBlobs := make([]db.EventPayloadBlob, len(uniqueKeys))
	for workspaceUUID, blobUUIDs := range blobsByWorkspace {
		found, err := loadBlobs(ctx, workspaceUUID, blobUUIDs)
		if err != nil {
			return nil, err
		}
		for _, blobUUID := range blobUUIDs {
			blob, ok := found[blobUUID]
			if !ok {
				return nil, db.ErrNotFound
			}
			if blob.Bucket != s.objects.Name() {
				return nil, errStorageUnavailable
			}
			resolvedBlobs[seenKeys[blobKey{workspaceUUID: workspaceUUID, blobUUID: blobUUID}]] = blob
		}
	}
	hydrated := make([][]byte, len(uniqueKeys))
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(maxBlobHydrationConcurrency)
	for idx, blob := range resolvedBlobs {
		idx, blob := idx, blob
		group.Go(func() error {
			payload, err := readBlob(groupCtx, s.objects, blob)
			if err != nil {
				return err
			}
			hydrated[idx] = payload
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	for i := range restored {
		payload := restored[i].Payload
		if restored[i].PayloadBlobUUID != nil {
			key := blobKey{workspaceUUID: restored[i].WorkspaceUUID, blobUUID: *restored[i].PayloadBlobUUID}
			payload = hydrated[seenKeys[key]]
		}
		event, err := stripEchoFields(restored[i], payload)
		if err != nil {
			return nil, err
		}
		restored[i] = event
	}
	return restored, nil
}

func (s *Store) ListSessionEventsPage(ctx context.Context, params db.ListSessionEventsPageParams) ([]db.SessionEvent, bool, error) {
	events, more, err := s.database.ListSessionEventsPage(ctx, params)
	if err != nil {
		return nil, false, err
	}
	events, err = s.RestorePublicPage(ctx, events)
	return events, more, err
}

func (s *Store) GetSessionEvent(ctx context.Context, workspaceUUID, sessionID, eventID string) (db.SessionEvent, error) {
	event, err := s.database.GetSessionEvent(ctx, workspaceUUID, sessionID, eventID)
	if err != nil {
		return db.SessionEvent{}, err
	}
	return s.RestorePublic(ctx, event)
}

func (s *Store) AppendSessionEvents(ctx context.Context, workspaceUUID, sessionID string, events []db.SessionEvent, outcomes json.RawMessage) (db.SessionEventChanges, error) {
	return s.appendPublic(ctx, workspaceUUID, sessionID, events, outcomes, nil, nil, nil, nil, nil)
}

func (s *Store) AppendSessionInputRequest(ctx context.Context, workspaceUUID, sessionID string, events []db.SessionEvent, outcomes json.RawMessage, request db.SessionInputRequest) (db.SessionEventChanges, error) {
	return s.appendPublic(ctx, workspaceUUID, sessionID, events, outcomes, nil, nil, &request, nil, nil)
}

func (s *Store) AppendSessionUserEvents(ctx context.Context, workspaceUUID, sessionID string, events []db.SessionEvent, outcomes json.RawMessage, request *db.SessionInputRequest, oauthTurn *db.ChannelOAuthTurnGuard, enqueueTitle db.SessionTitleEnqueuer) (db.SessionEventChanges, error) {
	return s.appendPublic(ctx, workspaceUUID, sessionID, events, outcomes, nil, nil, request, oauthTurn, enqueueTitle)
}

func (s *Store) FindSessionInputRequest(ctx context.Context, session db.Session, request db.SessionInputRequest) (db.SessionEventChanges, bool, error) {
	changes, found, err := s.database.FindSessionInputRequest(ctx, session, request)
	if err != nil || !found {
		return db.SessionEventChanges{}, false, err
	}
	changes.Events, err = s.RestorePublicPage(ctx, changes.Events)
	return changes, true, err
}

func (s *Store) AppendSessionEventsIfAbsent(ctx context.Context, workspaceUUID, sessionID string, events []db.SessionEvent) (db.SessionEventChanges, error) {
	return s.appendPublic(ctx, workspaceUUID, sessionID, events, nil, s.database.AppendSessionEventsIfAbsent, nil, nil, nil, nil)
}

func (s *Store) AppendBrainClaimFailure(ctx context.Context, claim db.CodeSessionClaim, events []db.SessionEvent) (db.SessionEventChanges, error) {
	appendFailure := func(ctx context.Context, _, _ string, prepared []db.SessionEvent) (db.SessionEventChanges, error) {
		return s.database.AppendBrainClaimFailure(ctx, claim, prepared)
	}
	return s.appendPublic(ctx, claim.WorkspaceUUID, claim.SessionExternalID, events, nil, appendFailure, nil, nil, nil, nil)
}

func (s *Store) AppendSessionBudgetReachedEvents(ctx context.Context, workspaceUUID, sessionID string, events []db.SessionEvent, transition db.SessionBudgetTransition) (db.SessionEventChanges, error) {
	return s.appendPublic(ctx, workspaceUUID, sessionID, events, nil, nil, &transition, nil, nil, nil)
}

type appendSessionHistory func(context.Context, string, string, []db.SessionEvent) (db.SessionEventChanges, error)

func (s *Store) appendPublic(ctx context.Context, workspaceUUID, sessionID string, events []db.SessionEvent, outcomes json.RawMessage, appendHistory appendSessionHistory, transition *db.SessionBudgetTransition, request *db.SessionInputRequest, oauthTurn *db.ChannelOAuthTurnGuard, enqueueTitle db.SessionTitleEnqueuer) (db.SessionEventChanges, error) {
	session, found, err := s.database.GetSession(ctx, workspaceUUID, sessionID)
	if err != nil {
		return db.SessionEventChanges{}, err
	}
	if !found {
		return db.SessionEventChanges{}, db.ErrNotFound
	}
	if appendHistory != nil {
		events, err = s.skipPersistedLargeEvents(ctx, workspaceUUID, sessionID, events)
		if err != nil {
			return db.SessionEventChanges{}, err
		}
	}
	prepared, err := s.PreparePublic(ctx, session.OrganizationUUID, workspaceUUID, events)
	if err != nil {
		return db.SessionEventChanges{}, err
	}
	var changes db.SessionEventChanges
	if transition != nil {
		changes, err = s.database.AppendSessionBudgetReachedEvents(ctx, workspaceUUID, sessionID, prepared, *transition)
	} else if appendHistory != nil {
		changes, err = appendHistory(ctx, workspaceUUID, sessionID, prepared)
	} else {
		changes, err = s.database.AppendSessionUserEvents(ctx, workspaceUUID, sessionID, prepared, outcomes, request, oauthTurn, enqueueTitle)
	}
	if err != nil {
		return db.SessionEventChanges{}, err
	}
	if changes.Replayed {
		changes.Events, err = s.RestorePublicPage(ctx, changes.Events)
		return changes, err
	}
	originalUUIDs := make(map[string]string, len(events))
	for _, event := range events {
		originalUUIDs[event.ExternalID] = event.UUID
	}
	for i := range changes.Events {
		if changes.Events[i].EventType == "user.message" && originalUUIDs[changes.Events[i].ExternalID] != changes.Events[i].UUID {
			changes.Events[i], err = s.RestorePublic(ctx, changes.Events[i])
			if err != nil {
				return db.SessionEventChanges{}, err
			}
		}
	}
	changes.Events, err = RestoreCreatedPublic(changes.Events, events)
	return changes, err
}

// Avoid uploading already persisted events during worker replay. The insert still
// handles concurrent duplicates transactionally; their uploads become GC candidates.
func (s *Store) skipPersistedLargeEvents(ctx context.Context, workspaceUUID, sessionID string, events []db.SessionEvent) ([]db.SessionEvent, error) {
	missing := make([]db.SessionEvent, 0, len(events))
	for _, event := range events {
		if !needsBlobStorage(event.Payload) {
			missing = append(missing, event)
			continue
		}
		_, err := s.database.GetSessionEvent(ctx, workspaceUUID, sessionID, event.ExternalID)
		if errors.Is(err, db.ErrNotFound) {
			missing = append(missing, event)
		} else if err != nil {
			return nil, err
		}
	}
	return missing, nil
}

// RestoreCreatedPublic reuses original bytes only for rows inserted by this call.
// Idempotent conflicts must load the persisted event instead.
func RestoreCreatedPublic(created, originals []db.SessionEvent) ([]db.SessionEvent, error) {
	payloads := make(map[string]json.RawMessage, len(originals))
	uuidByID := make(map[string]string, len(originals))
	for _, event := range originals {
		if _, exists := payloads[event.ExternalID]; !exists {
			payloads[event.ExternalID] = event.Payload
			uuidByID[event.ExternalID] = event.UUID
		}
	}
	for i := range created {
		if err := liftTraceContext(&created[i]); err != nil {
			return nil, err
		}
		if payload, ok := payloads[created[i].ExternalID]; ok && uuidByID[created[i].ExternalID] == created[i].UUID && (created[i].PayloadBlobUUID != nil || strings.Contains(string(created[i].Payload), `"_echo_key"`)) {
			created[i].Payload = payload
		}
	}
	return created, nil
}

func (s *Store) AppendInternal(ctx context.Context, session db.CodeSession, epoch int64, inputs []db.AppendCodeSessionInternalEventInput) ([]db.CodeSessionInternalEvent, error) {
	prepared, err := s.skipPersistedInternalEvents(ctx, session.WorkspaceUUID, inputs)
	if err != nil {
		return nil, err
	}
	for i := range prepared {
		event := &prepared[i]
		summary, _, err := Summarize(event.Payload, event.EventType)
		if err != nil {
			return nil, err
		}
		event.Payload, event.PayloadBlobUUID, err = s.prepare(ctx, session.OrganizationUUID, session.WorkspaceUUID, event.Payload, summary)
		if err != nil {
			return nil, err
		}
	}
	created, err := s.database.AppendCodeSessionInternalEvents(ctx, session.ExternalID, epoch, prepared)
	if err != nil {
		return nil, err
	}
	originals := make(map[string]json.RawMessage, len(inputs))
	for _, event := range inputs {
		if _, exists := originals[event.ExternalID]; !exists {
			originals[event.ExternalID] = event.Payload
		}
	}
	for i := range created {
		created[i].Payload = originals[created[i].ExternalID]
	}
	return created, nil
}

func (s *Store) ListCodeSessionInternalEventsPage(ctx context.Context, params db.ListCodeSessionInternalEventsPageParams) ([]db.CodeSessionInternalEvent, bool, error) {
	events, more, err := s.database.ListCodeSessionInternalEventsPage(ctx, params)
	if err != nil {
		return nil, false, err
	}
	for i := range events {
		events[i].Payload, err = s.restore(ctx, events[i].WorkspaceUUID, events[i].Payload, events[i].PayloadBlobUUID)
		if err != nil {
			return nil, false, err
		}
	}
	return events, more, nil
}

// Preflight avoids S3 writes for replays; the insert still arbitrates concurrent requests.
func (s *Store) skipPersistedInternalEvents(ctx context.Context, workspaceUUID string, inputs []db.AppendCodeSessionInternalEventInput) ([]db.AppendCodeSessionInternalEventInput, error) {
	missing := make([]db.AppendCodeSessionInternalEventInput, 0, len(inputs))
	seen := make(map[string]bool, len(inputs))
	for _, event := range inputs {
		if event.IdempotencyKey != "" {
			if seen[event.IdempotencyKey] {
				continue
			}
			seen[event.IdempotencyKey] = true
			if needsBlobStorage(event.Payload) {
				exists, err := s.database.HasCodeSessionInternalEvent(ctx, workspaceUUID, event.IdempotencyKey)
				if err != nil {
					return nil, err
				}
				if exists {
					continue
				}
			}
		}
		missing = append(missing, event)
	}
	return missing, nil
}
