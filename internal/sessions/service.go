package sessions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"uuid"

	"github.com/go-chi/chi/v5"
	"go.opentelemetry.io/otel/trace"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/eventpayload"
	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
	"github.com/superduck-ai/open-managed-agents/internal/ids"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
	"github.com/superduck-ai/open-managed-agents/internal/networkpolicy"
	"github.com/superduck-ai/open-managed-agents/internal/secrets"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/open-managed-agents/internal/sessionresource"
	skillsapi "github.com/superduck-ai/open-managed-agents/internal/skills"
	"github.com/superduck-ai/open-managed-agents/internal/telemetry"
	"github.com/superduck-ai/open-managed-agents/internal/webtools"
)

func (h *Handler) create(w http.ResponseWriter, r *http.Request) error {
	principal, err := requireSessionManager(r)
	if err != nil {
		return err
	}
	body, err := httpapi.DecodeObjectBodyAs[sessionCreateRequest](w, r, maxSessionCreateBodySize)
	if err != nil {
		return invalidSessionCreateBody(err)
	}
	created, err := h.createFromBody(r, principal, *body)
	if err != nil {
		return err
	}
	response, err := h.responseFromCreatedSession(r, created, len(body.Resources) == 0)
	if err != nil {
		return internalError("Could not create session", fmt.Errorf("load session %q response: %w", created.ExternalID, err))
	}
	trace.SpanFromContext(r.Context()).SetAttributes(telemetry.AttrSessionID.String(created.ExternalID))
	httpapi.WriteJSON(w, http.StatusOK, response)
	return nil
}

// CreateChannelSession 使用原生持久化路径，仅接受服务内已解析的渠道身份绑定。
func (h *Handler) CreateChannelSession(ctx context.Context, principal auth.Principal, payload []byte, binding db.InsertSessionIdentityParams) (string, error) {
	var body sessionCreateRequest
	if err := json.Unmarshal(payload, &body); err != nil {
		return "", invalidSessionCreateBody(err)
	}
	request, err := http.NewRequestWithContext(auth.WithPrincipal(ctx, principal), http.MethodPost, "/v1/sessions", nil)
	if err != nil {
		return "", err
	}
	body.identityBinding = &binding
	created, err := h.createFromBody(request, principal, body)
	return created.ExternalID, err
}

func (h *Handler) createFromBody(r *http.Request, principal auth.Principal, body sessionCreateRequest) (db.Session, error) {
	identityUUID, err := h.requestedSessionIdentity(r.Context(), principal, body.IdentityID)
	if err != nil {
		return db.Session{}, err
	}
	if identityUUID != "" && body.identityBinding == nil {
		body.identityBinding = &db.InsertSessionIdentityParams{IdentityUUID: identityUUID, ScopeKind: "console", ScopeKey: "console"}
	}
	agent, snapshot, err := h.resolveAgent(r, principal, body.Agent)
	if err != nil {
		return db.Session{}, invalidRequest(err)
	}
	environmentID, err := parseRequiredRawString(body.EnvironmentID, "environment_id")
	if err != nil {
		return db.Session{}, invalidRequest(err)
	}
	env, err := h.db.GetEnvironment(r.Context(), principal.WorkspaceUUID, environmentID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return db.Session{}, environmentNotFound(environmentID, err)
		}
		return db.Session{}, internalError("Could not create session", fmt.Errorf("get environment %q for session: %w", environmentID, err))
	}
	if env.ArchivedAt != nil {
		return db.Session{}, invalidRequest(errors.New("environment must not be archived"))
	}
	if err := webtools.ValidateSession(env.Config, snapshot); err != nil {
		return db.Session{}, invalidRequest(err)
	}
	if err := networkpolicy.ValidateSessionMCPHosts(env.Config, snapshot); err != nil {
		return db.Session{}, invalidRequest(err)
	}
	if err := skillsapi.NewRuntimeResolver(h.db).ValidateAgentSnapshot(r.Context(), principal.WorkspaceUUID, snapshot); err != nil {
		return db.Session{}, mapSkillReferenceValidationError(err)
	}
	metadata, err := httpapi.NormalizeMetadata(rawOrDefault(body.Metadata, `{}`), validateMetadataEntries)
	if err != nil {
		return db.Session{}, invalidRequest(err)
	}
	title, err := nullableStringOrMissing(body.Title, "title")
	if err != nil {
		return db.Session{}, invalidRequest(err)
	}
	vaultIDs, err := h.normalizeVaultIDs(r, principal, rawOrDefault(body.VaultIDs, `[]`))
	if err != nil {
		return db.Session{}, mapVaultBindingError(err)
	}
	sessionBudgetRaw, err := h.prepareCreateBudget(r.Context(), principal, snapshot, body.Budget)
	if err != nil {
		return db.Session{}, err
	}

	sessionID, err := ids.New("sesn_")
	if err != nil {
		return db.Session{}, internalError("Could not generate session ID", fmt.Errorf("generate session ID: %w", err))
	}
	threadID, err := ids.New("sthr_")
	if err != nil {
		return db.Session{}, internalError("Could not generate thread ID", fmt.Errorf("generate thread ID: %w", err))
	}
	now := time.Now().UTC()
	resources, err := h.resourcesFromCreate(r, principal, sessionID, body.Resources, now)
	if err != nil {
		return db.Session{}, mapResourceBuildError(err)
	}
	if err := validateEnvironmentSessionResources(env, resources); err != nil {
		return db.Session{}, err
	}
	executionRuntime, err := h.resolveExecutionRuntime(env, body.ExecutionRuntime)
	if err != nil {
		return db.Session{}, invalidRequest(err)
	}
	environmentWork, err := h.buildInitialEnvironmentWork(r, principal, env, resources, executionRuntime, now)
	if err != nil {
		return db.Session{}, err
	}
	resourceInputs, err := sessionResourceWriteInputs(resources)
	if err != nil {
		return db.Session{}, mapResourceBuildError(err)
	}
	input := db.CreateSessionInput{
		IdentityBinding: body.identityBinding,
		Session: db.Session{
			UUID:                  uuid.NewV4().String(),
			ExternalID:            sessionID,
			OrganizationUUID:      principal.OrganizationUUID,
			WorkspaceUUID:         principal.WorkspaceUUID,
			CreatedByAPIKeyUUID:   principal.APIKeyUUID,
			RuntimeUserUUID:       principal.RuntimeUserUUID(),
			ExecutionRuntime:      executionRuntime,
			EnvironmentUUID:       env.UUID,
			EnvironmentExternalID: env.ExternalID,
			AgentUUID:             agent.UUID,
			AgentExternalID:       agent.ExternalID,
			AgentVersion:          agent.CurrentVersion,
			AgentSnapshot:         snapshot,
			Title:                 title,
			Metadata:              metadata,
			VaultIDs:              vaultIDs,
			Status:                "idle",
			Budget:                sessionBudgetRaw,
			Usage:                 json.RawMessage(`{}`),
			Stats:                 json.RawMessage(`{}`),
			OutcomeEvaluations:    json.RawMessage(`[]`),
			CreatedAt:             now,
			UpdatedAt:             now,
		},
		Thread: db.SessionThread{
			UUID:             uuid.NewV4().String(),
			ExternalID:       threadID,
			OrganizationUUID: principal.OrganizationUUID,
			WorkspaceUUID:    principal.WorkspaceUUID,
			AgentSnapshot:    snapshot,
			Status:           "idle",
			Usage:            json.RawMessage(`{}`),
			Stats:            json.RawMessage(`{}`),
			CreatedAt:        now,
			UpdatedAt:        now,
		},
		Resources: resourceInputs,
		Work:      environmentWork,
	}
	events, prepared, err := h.prepareCreateInitialEvents(r, principal, &input.Session, body.InitialEvents, now)
	if err != nil {
		return db.Session{}, err
	}
	created, _, _, _, persisted, err := h.db.CreateSessionWithEvents(r.Context(), input, prepared, h.enqueueTitle)
	if err != nil {
		if mapped, ok := mapSessionCreateError(err); ok {
			return db.Session{}, mapped
		}
		return db.Session{}, internalError("Could not create session", fmt.Errorf("create session %q: %w", sessionID, err))
	}
	if err := h.syncInitializeCloudHarness(r.Context(), env, created); err != nil {
		return db.Session{}, err
	}
	if err := h.publishCreatedSessionEvents(r.Context(), principal, created, events, persisted); err != nil {
		return db.Session{}, err
	}
	return created, nil
}

func (h *Handler) prepareCreateInitialEvents(r *http.Request, principal auth.Principal, session *db.Session, raw json.RawMessage, now time.Time) ([]db.SessionEvent, []db.SessionEvent, error) {
	events, err := normalizeSessionInitialEvents(session, raw, now)
	if err != nil {
		return nil, nil, invalidRequest(err)
	}
	if err := h.validateMessageFileSources(r.Context(), *session, events); err != nil {
		return nil, nil, err
	}
	attachTraceContext(r, events)
	prepared, err := h.eventPayloads.PreparePublic(r.Context(), principal.OrganizationUUID, principal.WorkspaceUUID, events)
	if err != nil {
		return nil, nil, internalError("Could not prepare initial events", err)
	}
	return events, prepared, nil
}

func (h *Handler) buildInitialEnvironmentWork(
	r *http.Request,
	principal auth.Principal,
	env db.Environment,
	resources []normalizedSessionResource,
	runtime string,
	now time.Time,
) (db.EnvironmentWork, error) {
	if runtime == sessioncontract.CloudHarnessRuntime && h.cloudHarnessInitializer != nil {
		return db.EnvironmentWork{}, nil
	}
	workID, err := ids.New("work_")
	if err != nil {
		return db.EnvironmentWork{}, internalError("Could not generate work ID", fmt.Errorf("generate work ID: %w", err))
	}
	var workSecret *string
	if selfHostedMemoryCredentialRequired(env, resources) {
		secret, secretErr := auth.NewWorkSecret(auth.WorkTokenScope{WorkspaceUUID: principal.WorkspaceUUID, EnvironmentID: env.ExternalID, WorkID: workID})
		if secretErr != nil {
			return db.EnvironmentWork{}, internalError("Could not create work credential", secretErr)
		}
		workSecret = &secret
	}
	return db.EnvironmentWork{
		TraceParent:           telemetry.TraceParent(r.Context()),
		UUID:                  uuid.NewV4().String(),
		ExternalID:            workID,
		OrganizationUUID:      principal.OrganizationUUID,
		WorkspaceUUID:         principal.WorkspaceUUID,
		EnvironmentUUID:       env.UUID,
		EnvironmentExternalID: env.ExternalID,
		Metadata:              json.RawMessage(`{}`),
		State:                 "queued",
		Secret:                workSecret,
		CreatedAt:             now,
		UpdatedAt:             now,
	}, nil
}

func (h *Handler) publishCreatedSessionEvents(ctx context.Context, principal auth.Principal, created db.Session, events, persisted []db.SessionEvent) error {
	if len(events) == 0 {
		h.enqueuePrincipalWebhook(ctx, principal, "session.status_idled", created.ExternalID, nil, created.CreatedAt)
		return nil
	}
	restored, err := eventpayload.RestoreCreatedPublic(persisted, events)
	if err != nil {
		return internalError("Could not create session", fmt.Errorf("restore session %q events: %w", created.ExternalID, err))
	}
	h.publishSessionEvents(ctx, restored)
	h.enqueueWebhooksForSessionEvents(ctx, created.WorkspaceUUID, created.ExternalID, restored)
	h.wakeCloudHarnessInitialEvents(created)
	return nil
}

func (h *Handler) shouldSyncInitializeCloudHarness(session db.Session) bool {
	return session.ExecutionRuntime == sessioncontract.CloudHarnessRuntime && h.cloudHarnessInitializer != nil
}

func (h *Handler) syncInitializeCloudHarness(ctx context.Context, env db.Environment, session db.Session) error {
	if !h.shouldSyncInitializeCloudHarness(session) {
		return nil
	}
	if err := h.cloudHarnessInitializer.InitializeCloudHarnessSession(ctx, env, session); err != nil {
		return internalError("Could not create session", fmt.Errorf("initialize cloud harness session %q: %w", session.ExternalID, err))
	}
	return nil
}

func (h *Handler) wakeCloudHarnessInitialEvents(session db.Session) {
	if session.ExecutionRuntime != sessioncontract.CloudHarnessRuntime || h.codeSessions == nil {
		return
	}
	scope := db.HarnessTurnRef{
		OrganizationUUID: session.OrganizationUUID,
		WorkspaceUUID:    session.WorkspaceUUID,
		SessionUUID:      session.UUID,
	}
	h.codeSessions.TriggerHarnessSessionWake(scope)
	h.codeSessions.TriggerHarnessSessionTurnDispatch(scope)
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) error {
	principal, err := requireSessionManager(r)
	if err != nil {
		return err
	}
	limit, err := httpapi.ParseLimit(r, 1000)
	if err != nil {
		return invalidRequest(err)
	}
	order, err := parseOrder(r, "desc")
	if err != nil {
		return invalidRequest(err)
	}
	includeArchived, err := parseOptionalBool(r, "include_archived")
	if err != nil {
		return invalidRequest(err)
	}
	agentVersion, err := parseOptionalPositiveInt(r, "agent_version")
	if err != nil {
		return invalidRequest(err)
	}
	createdAtGT, err := httpapi.ParseOptionalTime(r, "created_at[gt]")
	if err != nil {
		return invalidRequest(err)
	}
	createdAtGTE, err := httpapi.ParseOptionalTime(r, "created_at[gte]")
	if err != nil {
		return invalidRequest(err)
	}
	createdAtLT, err := httpapi.ParseOptionalTime(r, "created_at[lt]")
	if err != nil {
		return invalidRequest(err)
	}
	createdAtLTE, err := httpapi.ParseOptionalTime(r, "created_at[lte]")
	if err != nil {
		return invalidRequest(err)
	}
	cursorBinding := sessionCursorBinding{
		Order:        order,
		CreatedAtGT:  createdAtGT,
		CreatedAtGTE: createdAtGTE,
		CreatedAtLT:  createdAtLT,
		CreatedAtLTE: createdAtLTE,
	}
	cursor, err := decodeSessionCursor(r.URL.Query().Get("page"), cursorBinding)
	if err != nil {
		return invalidRequest(err)
	}
	statuses, err := parseRepeatedStatuses(r)
	if err != nil {
		return invalidRequest(err)
	}
	records, hasMore, err := h.db.ListSessionsPage(r.Context(), db.ListSessionsPageParams{
		WorkspaceUUID:   principal.WorkspaceUUID,
		Limit:           limit,
		Cursor:          cursor,
		Order:           order,
		IncludeArchived: includeArchived,
		AgentExternalID: strings.TrimSpace(r.URL.Query().Get("agent_id")),
		AgentVersion:    agentVersion,
		DeploymentID:    strings.TrimSpace(r.URL.Query().Get("deployment_id")),
		MemoryStoreID:   strings.TrimSpace(r.URL.Query().Get("memory_store_id")),
		Statuses:        statuses,
		CreatedAtGT:     createdAtGT,
		CreatedAtGTE:    createdAtGTE,
		CreatedAtLT:     createdAtLT,
		CreatedAtLTE:    createdAtLTE,
	})
	if err != nil {
		return internalError("Could not list sessions", fmt.Errorf("list sessions: %w", err))
	}
	data := make([]sessionResponse, 0, len(records))
	for _, record := range records {
		response, err := h.responseFromSession(r, record, false)
		if err != nil {
			return internalError("Could not list sessions", fmt.Errorf("load session %q response: %w", record.ExternalID, err))
		}
		data = append(data, response)
	}
	var nextPage *string
	var prevPage *string
	if len(records) > 0 {
		if cursor != nil && cursor.Backward {
			value := encodeSessionCursor(records[len(records)-1], false, cursorBinding)
			nextPage = &value
			if hasMore {
				prevValue := encodeSessionCursor(records[0], true, cursorBinding)
				prevPage = &prevValue
			}
		} else {
			if hasMore {
				value := encodeSessionCursor(records[len(records)-1], false, cursorBinding)
				nextPage = &value
			}
			if cursor != nil {
				prevValue := encodeSessionCursor(records[0], true, cursorBinding)
				prevPage = &prevValue
			}
		}
	}
	httpapi.WriteJSON(w, http.StatusOK, sessionListPageResponse{Data: data, NextPage: nextPage, PrevPage: prevPage})
	return nil
}

func (h *Handler) retrieveRoute(w http.ResponseWriter, r *http.Request) error {
	sessionID := chi.URLParam(r, "session_id")

	session, err := h.authorizeSession(r, sessionID, sessionAccessRead)
	if err != nil {
		return err
	}
	response, err := h.responseFromSession(r, session, true)
	if err != nil {
		return internalError("Could not retrieve session", fmt.Errorf("load session %q response: %w", sessionID, err))
	}
	httpapi.WriteJSON(w, http.StatusOK, response)
	return nil
}

func (h *Handler) updateRoute(w http.ResponseWriter, r *http.Request) error {
	principal, err := requireSessionManager(r)
	if err != nil {
		return err
	}
	sessionID := chi.URLParam(r, "session_id")

	body, err := httpapi.DecodeObjectBodyAs[sessionMutationRequest](w, r, maxSessionBodySize)
	if err != nil {
		return invalidRequest(err)
	}
	var updated db.Session
	for range 3 {
		updated, err = h.updateSession(r, principal, sessionID, body)
		if !errors.Is(err, db.ErrSessionUpdateConflict) {
			break
		}
	}
	if err != nil {
		if errors.Is(err, db.ErrSessionUpdateConflict) {
			return sessionUpdateConflict(err)
		}
		return err
	}
	response, err := h.responseFromSession(r, updated, true)
	if err != nil {
		return internalError("Could not update session", fmt.Errorf("load updated session %q response: %w", sessionID, err))
	}
	httpapi.WriteJSON(w, http.StatusOK, response)
	return nil
}

func (h *Handler) updateSession(r *http.Request, principal auth.Principal, sessionID string, body *sessionMutationRequest) (db.Session, error) {
	ctx := r.Context()
	current, found, err := h.db.GetSession(ctx, principal.WorkspaceUUID, sessionID)
	if err != nil {
		return db.Session{}, mapSessionLoadError(err, sessionID)
	}
	if !found {
		return db.Session{}, mapSessionLoadError(db.ErrNotFound, sessionID)
	}
	next, err := h.patchSession(r, current, body)
	if err != nil {
		return db.Session{}, err
	}
	var replacementLimit int64
	if len(body.Budget) != 0 {
		replacementLimit, _ = sessionBudgetAmount(next)
	}
	fields := changedSessionFields(current, next)
	if len(fields) == 0 {
		if err := h.db.CheckSessionBudget(ctx, current, replacementLimit); err != nil {
			return db.Session{}, mapSessionLoadError(err, sessionID)
		}
		return current, nil
	}
	event, err := h.sessionUpdatedEvent(next, fields)
	if err != nil {
		return db.Session{}, internalError("Could not build session update event", err)
	}
	events := []db.SessionEvent{event}
	prepared, err := h.eventPayloads.PreparePublic(ctx, current.OrganizationUUID, current.WorkspaceUUID, events)
	if err != nil {
		return db.Session{}, internalError("Could not prepare session update event", err)
	}
	updated, stored, err := h.db.UpdateSession(ctx, next, prepared[0], replacementLimit)
	if errors.Is(err, db.ErrSessionUpdateConflict) {
		return db.Session{}, err
	}
	if err != nil {
		return db.Session{}, mapSessionLoadError(err, sessionID)
	}
	stored.Payload = event.Payload
	h.publishSessionEvents(ctx, []db.SessionEvent{stored})
	if updated.ExecutionRuntime == sessioncontract.CloudHarnessRuntime && len(body.Budget) > 0 && updated.BudgetReachedAt == nil {
		scope := db.HarnessTurnRef{
			OrganizationUUID: updated.OrganizationUUID,
			WorkspaceUUID:    updated.WorkspaceUUID,
			SessionUUID:      updated.UUID,
		}
		h.codeSessions.TriggerHarnessSessionWake(scope)
		h.codeSessions.TriggerHarnessSessionTurnDispatch(scope)
	}
	h.enqueuePrincipalWebhook(ctx, principal, stored.EventType, updated.ExternalID, nil, updated.UpdatedAt)
	return updated, nil
}

func (h *Handler) patchSession(r *http.Request, current db.Session, body *sessionMutationRequest) (db.Session, error) {
	if current.ArchivedAt != nil || current.Status == "terminated" {
		return db.Session{}, invalidRequest(errSessionUpdateInactive)
	}
	if len(body.Agent) > 0 && current.Status != "idle" {
		return db.Session{}, invalidRequest(errSessionAgentUpdateRequiresIdle)
	}
	if len(body.VaultIDs) > 0 {
		return db.Session{}, invalidRequest(errSessionVaultUpdateUnsupported)
	}
	if len(body.EnvironmentID) > 0 || len(body.Resources) > 0 {
		return db.Session{}, invalidRequest(errSessionUpdateCreateOnly)
	}
	next := current
	var err error
	if len(body.Title) > 0 {
		next.Title, err = sessionUpdateTitle(body.Title)
		if err != nil {
			return db.Session{}, invalidRequest(err)
		}
	}
	if len(body.Metadata) > 0 {
		next.Metadata, err = httpapi.PatchMetadata(next.Metadata, body.Metadata, validateMetadataEntries)
		if err != nil {
			return db.Session{}, invalidRequest(err)
		}
	}
	if len(body.Agent) > 0 {
		next.AgentSnapshot, err = patchSessionAgent(next.AgentSnapshot, body.Agent)
		if err != nil {
			return db.Session{}, invalidRequest(err)
		}
		env, err := h.db.GetEnvironment(r.Context(), current.WorkspaceUUID, current.EnvironmentExternalID)
		if err != nil {
			if errors.Is(err, db.ErrNotFound) {
				return db.Session{}, environmentNotFound(current.EnvironmentExternalID, err)
			}
			return db.Session{}, internalError("Could not update session", fmt.Errorf("get environment: %w", err))
		}
		if err := webtools.ValidateSession(env.Config, next.AgentSnapshot); err != nil {
			return db.Session{}, invalidRequest(err)
		}
	}
	if len(body.Budget) > 0 {
		if err := h.applyBudgetUpdate(r, &next, body.Budget); err != nil {
			return db.Session{}, err
		}
	}
	if len(body.Agent) > 0 && len(next.Budget) > 0 {
		if err := h.codeSessions.Billing().ValidateSnapshot(r.Context(), next.OrganizationUUID, next.WorkspaceUUID, next.AgentSnapshot); err != nil {
			return db.Session{}, budgetValidationError(err)
		}
	}
	return next, nil
}

// applyBudgetUpdate mutates next per the session budget update contract: a
// JSON null removes the cap (one-way), an object replaces it with a value that
// must be strictly greater than the session's consumed list cost. Accepted
// updates automatically re-arm enforcement (clear budget_reached_at).
func (h *Handler) applyBudgetUpdate(r *http.Request, next *db.Session, raw json.RawMessage) error {
	budget, removed, err := ParseBudgetInput(raw)
	if err != nil {
		return invalidRequest(err)
	}
	if removed {
		if len(next.Budget) == 0 {
			return invalidRequest(errors.New("session has no budget to remove"))
		}
		next.Budget = nil
		next.BudgetReachedAt = nil
		removedAt := time.Now().UTC()
		next.BudgetRemovedAt = &removedAt
		return nil
	}
	if budget == nil {
		return nil
	}
	if len(next.Budget) == 0 {
		return invalidRequest(errors.New("budgets can only be attached when creating a session"))
	}
	if next.BudgetRemovedAt != nil {
		return invalidRequest(errors.New("a removed budget cannot be added again"))
	}
	// Validate the final agent snapshot: a same-request agent patch could
	// otherwise introduce an unpriced model that silently accrues no cost.
	if err := h.codeSessions.Billing().ValidateSnapshot(r.Context(), next.OrganizationUUID, next.WorkspaceUUID, next.AgentSnapshot); err != nil {
		return budgetValidationError(err)
	}
	totals, err := h.db.SumSessionUsageTotals(r.Context(), next.WorkspaceUUID, next.ExternalID)
	if err != nil {
		return internalError("Could not update session", fmt.Errorf("sum session usage: %w", err))
	}
	if sessionCostReached(totals, budget.MaxListCost.Amount) {
		return invalidRequest(errors.New("budget.max_list_cost must be greater than the session's consumed list cost"))
	}
	encoded, err := httpapi.MarshalRaw(budget)
	if err != nil {
		return invalidRequest(err)
	}
	next.Budget = encoded
	next.BudgetReachedAt = nil
	next.BudgetRemovedAt = nil
	return nil
}

func (h *Handler) archiveRoute(w http.ResponseWriter, r *http.Request) error {
	principal, err := requireSessionManager(r)
	if err != nil {
		return err
	}
	sessionID := chi.URLParam(r, "session_id")
	archived, err := h.archiveSession(r.Context(), principal, sessionID)
	if err != nil {
		return mapSessionLoadError(err, sessionID)
	}
	response, err := h.responseFromSession(r, archived, true)
	if err != nil {
		return internalError("Could not archive session", fmt.Errorf("load archived session %q response: %w", sessionID, err))
	}
	httpapi.WriteJSON(w, http.StatusOK, response)
	return nil
}

func (h *Handler) archiveSession(ctx context.Context, principal auth.Principal, sessionID string) (db.Session, error) {
	removal, changed, err := h.db.ArchiveSession(ctx, principal.WorkspaceUUID, sessionID)
	if err != nil {
		return db.Session{}, err
	}
	h.finishSessionRemoval(ctx, removal)
	archived := removal.Session
	if changed && len(removal.StatusEvents) == 0 {
		h.enqueuePrincipalWebhook(ctx, principal, "session.status_terminated", archived.ExternalID, nil, *archived.ArchivedAt)
	}
	h.enqueueSessionSandboxReclaims(ctx, archived)
	return archived, nil
}

func (h *Handler) deleteRoute(w http.ResponseWriter, r *http.Request) error {
	principal, err := requireSessionManager(r)
	if err != nil {
		return err
	}
	sessionID := chi.URLParam(r, "session_id")
	primary, found, err := h.db.GetPrimarySessionThread(r.Context(), principal.WorkspaceUUID, sessionID)
	if err != nil {
		return mapSessionLoadError(err, sessionID)
	}
	if !found {
		return mapSessionLoadError(db.ErrNotFound, sessionID)
	}
	removal, err := h.db.DeleteSession(r.Context(), principal.WorkspaceUUID, sessionID)
	if err != nil {
		return mapSessionLoadError(err, sessionID)
	}
	occurredAt := time.Now().UTC()
	h.finishSessionRemoval(r.Context(), removal)
	deleted := removal.Session
	h.enqueueSessionSandboxReclaims(r.Context(), deleted)
	deletedEvent, err := h.simpleSessionEvent("session.deleted", sessionID, &primary.ExternalID)
	if err == nil {
		deletedEvent.WorkspaceUUID = deleted.WorkspaceUUID
		deletedEvent.SessionExternalID = sessionID
		h.publishSessionEvents(r.Context(), []db.SessionEvent{deletedEvent})
	}
	h.enqueuePrincipalWebhook(r.Context(), principal, "session.deleted", deleted.ExternalID, nil, occurredAt)
	httpapi.WriteJSON(w, http.StatusOK, deleteResponse{ID: sessionID, Type: "session_deleted"})
	return nil
}

func (h *Handler) enqueueSessionSandboxReclaims(ctx context.Context, session db.Session) {
	if h.sandboxReclaims != nil {
		if err := h.sandboxReclaims.EnqueueRemovedSession(ctx, session); err != nil {
			h.logger.ErrorContext(ctx, "schedule removed session sandbox reclamation", "session_id", session.ExternalID, "error", err)
		}
	}
}

func (h *Handler) finishSessionRemoval(ctx context.Context, removal db.SessionRemoval) {
	h.codeSessions.PurgeWorkerEvents(ctx, removal.CodeSessionIDs)
	if removal.Session.ExecutionRuntime == sessioncontract.CloudHarnessRuntime {
		if removal.SessionRetired {
			h.codeSessions.PublishHarnessControl(ctx, db.HarnessControlSignal{
				Action:      db.HarnessControlActionCancel,
				Reason:      db.HarnessControlReasonSessionTerminated,
				SessionUUID: removal.Session.UUID,
			})
			h.codeSessions.PurgeHarnessSession(ctx, removal.Session.UUID)
		} else if removal.ArchivedThreadUUID != "" {
			h.codeSessions.PublishHarnessControl(ctx, db.HarnessControlSignal{
				Action:      db.HarnessControlActionCancel,
				Reason:      db.HarnessControlReasonThreadArchived,
				SessionUUID: removal.Session.UUID,
				ThreadUUID:  removal.ArchivedThreadUUID,
			})
			h.codeSessions.PurgeHarnessThread(ctx, removal.Session.UUID, removal.ArchivedThreadUUID)
		}
	}
	h.publishSessionEvents(ctx, removal.StatusEvents)
	h.enqueueWebhooksForSessionEvents(ctx, removal.Session.WorkspaceUUID, removal.Session.ExternalID, removal.StatusEvents)
}

func (h *Handler) listEventsRoute(w http.ResponseWriter, r *http.Request) error {
	return h.listEvents(w, r, chi.URLParam(r, "session_id"), "")
}

func (h *Handler) listThreadEventsRoute(w http.ResponseWriter, r *http.Request) error {
	sessionID := chi.URLParam(r, "session_id")
	threadID := chi.URLParam(r, "thread_id")
	session, err := h.authorizeSession(r, sessionID, sessionAccessEventsRead)
	if err != nil {
		return err
	}
	if _, err := h.db.GetSessionThread(r.Context(), workspaceUUIDFromRequest(r), sessionID, threadID); err != nil {
		return mapThreadLoadError(err, threadID)
	}
	if err := h.backfillSubagentThreadEventsIfEmpty(r.Context(), session, threadID); err != nil {
		h.logger.ErrorContext(r.Context(), "backfill subagent thread events", "session_id", sessionID, "thread_id", threadID, "error", err)
	}
	return h.listEvents(w, r, sessionID, threadID)
}

func (h *Handler) backfillSubagentThreadEventsIfEmpty(ctx context.Context, session db.Session, threadID string) error {
	threadID = strings.TrimSpace(threadID)
	if h == nil || h.codeSessions == nil || threadID == "" {
		return nil
	}
	existing, _, err := h.db.ListSessionEventsPage(ctx, db.ListSessionEventsPageParams{
		WorkspaceUUID:     session.WorkspaceUUID,
		SessionExternalID: session.ExternalID,
		ThreadExternalID:  threadID,
		Limit:             1,
		Order:             "asc",
	})
	if err != nil || len(existing) > 0 {
		return err
	}
	codeSession, err := h.db.GetCodeSessionBySessionExternalID(ctx, session.WorkspaceUUID, session.ExternalID)
	if errors.Is(err, db.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return h.codeSessions.PublishSubagentInternalEvents(ctx, codeSession)
}

func (h *Handler) listEvents(w http.ResponseWriter, r *http.Request, sessionID, threadID string) error {
	session, err := h.authorizeSession(r, sessionID, sessionAccessEventsRead)
	if err != nil {
		return err
	}
	limit, err := httpapi.ParseLimit(r, 1000)
	if err != nil {
		return invalidRequest(err)
	}
	order, err := parseOrder(r, "asc")
	if err != nil {
		return invalidRequest(err)
	}
	cursor, err := decodeEventCursor(r.URL.Query().Get("page"), order)
	if err != nil {
		return invalidRequest(err)
	}
	createdAtGT, err := httpapi.ParseOptionalTime(r, "created_at[gt]")
	if err != nil {
		return invalidRequest(err)
	}
	createdAtGTE, err := httpapi.ParseOptionalTime(r, "created_at[gte]")
	if err != nil {
		return invalidRequest(err)
	}
	createdAtLT, err := httpapi.ParseOptionalTime(r, "created_at[lt]")
	if err != nil {
		return invalidRequest(err)
	}
	createdAtLTE, err := httpapi.ParseOptionalTime(r, "created_at[lte]")
	if err != nil {
		return invalidRequest(err)
	}
	useInputReceivedAt := session.ExecutionRuntime == sessioncontract.CloudHarnessRuntime
	records, hasMore, err := h.eventPayloads.ListSessionEventsPage(r.Context(), db.ListSessionEventsPageParams{

		WorkspaceUUID:     session.WorkspaceUUID,
		SessionExternalID: sessionID,
		ThreadExternalID:  threadID,
		PrimaryOnly:       threadID == "",
		Limit:             limit,
		Cursor:            cursor,
		Order:             order,
		Types:             parseRepeatedQuery(r, "types[]", "types"),
		CreatedAtGT:       createdAtGT,
		CreatedAtGTE:      createdAtGTE,
		CreatedAtLT:       createdAtLT,
		CreatedAtLTE:      createdAtLTE,
	})
	if errors.Is(err, db.ErrInvalidCursor) {
		return invalidRequest(err)
	}
	if err != nil {
		return internalError("Could not list events", fmt.Errorf("list session %q events: %w", sessionID, err))
	}
	hiddenPrimaryToolUseIDs, err := h.primaryOrphanToolUseIDsWithChildCopies(r.Context(), sessionID, threadID, records)
	if err != nil {
		return internalError("Could not list events", fmt.Errorf("list session %q child tool projections: %w", sessionID, err))
	}
	data := make([]json.RawMessage, 0, len(records))
	for _, record := range records {
		if !maevents.IsPublicSessionHistoryEvent(record.EventType) {
			continue
		}
		if primaryToolProjectionHidden(record, hiddenPrimaryToolUseIDs) {
			continue
		}
		data = append(data, sessionEventPayloadForResponse(record, threadID, useInputReceivedAt))
	}
	var nextPage *string
	if hasMore && len(records) > 0 {
		value := EncodeEventCursor(records[len(records)-1].ExternalID, order)
		nextPage = &value
	}
	httpapi.WriteJSON(w, http.StatusOK, pageResponse[json.RawMessage]{Data: data, NextPage: nextPage})
	return nil
}

func (h *Handler) sendEventsRoute(w http.ResponseWriter, r *http.Request) error {
	sessionID := chi.URLParam(r, "session_id")
	body, err := httpapi.DecodeObjectBodyAs[sessionEventsRequest](w, r, maxSessionBodySize)
	if err != nil {
		return invalidRequest(err)
	}
	if len(body.Events) == 0 {
		return invalidRequest(errors.New("events is required"))
	}
	var inputs []json.RawMessage
	if err := json.Unmarshal(body.Events, &inputs); err != nil || len(inputs) == 0 {
		return invalidRequest(errors.New("events must be a non-empty array"))
	}

	session, err := h.authorizeSession(r, sessionID, sessionAccessEventsSend)
	if err != nil {
		return err
	}
	request, err := sessionInputRequest(r.Header.Get("Idempotency-Key"), body.Events)
	if err != nil {
		return invalidRequest(err)
	}
	if request != nil {
		changes, found, err := h.eventPayloads.FindSessionInputRequest(r.Context(), session, *request)
		if err != nil {
			return mapSessionLoadError(err, sessionID)
		}
		if found {
			return h.deliverSessionInputChanges(w, r, session, changes, request)
		}
	}
	if h.admitExecution != nil && eventBatchStartsRound(inputs) {
		if err := h.admitExecution(r.Context(), session.OrganizationUUID, session.WorkspaceUUID, session.ExternalID, true); err != nil {
			return err
		}
	}
	if session.BudgetReachedAt != nil {
		inputs, err = filterEventsAtBudgetCap(inputs)
		if err != nil {
			return err
		}
		if len(inputs) == 0 {
			if request != nil {
				changes, err := h.eventPayloads.AppendSessionInputRequest(r.Context(), session.WorkspaceUUID, session.ExternalID, nil, nil, *request)
				if err != nil {
					return mapSessionLoadError(err, sessionID)
				}
				return h.deliverSessionInputChanges(w, r, session, changes, request)
			}
			httpapi.WriteJSON(w, http.StatusOK, sendEventsResponse{Data: []json.RawMessage{}})
			return nil
		}
	}
	annotateSessionInputShape(r.Context(), inputs)
	now := time.Now().UTC()
	events := make([]db.SessionEvent, 0, len(inputs))
	var outcomesChanged bool
	normalizedSession := session
	for _, raw := range inputs {
		event, outcomes, changed, err := normalizeInputEvent(normalizedSession, raw, now)
		if err != nil {
			recordSessionEventsRejected(r.Context(), "invalid")
			return invalidRequest(err)
		}
		if changed {
			normalizedSession.OutcomeEvaluations = outcomes
			outcomesChanged = true
		}
		events = append(events, event)
	}
	if err := validateHarnessInputs(session, events); err != nil {
		return invalidRequest(err)
	}
	if err := h.validateMessageFileSources(r.Context(), session, events); err != nil {
		return err
	}
	attachTraceContext(r, events)
	h.captureHarnessInterruptPreviews(r.Context(), session, events)
	var outcomeEvaluations json.RawMessage
	if outcomesChanged {
		outcomeEvaluations = normalizedSession.OutcomeEvaluations
	}
	changes, err := h.eventPayloads.AppendSessionUserEventsForSession(r.Context(), session, events, outcomeEvaluations, request, h.enqueueTitle)
	if err != nil {
		recordSessionEventsRejected(r.Context(), sessionEventRejectionReason(err))
		if errors.Is(err, db.ErrInvalidState) {
			return invalidRequest(errors.New("archived sessions do not accept new events"))
		}
		return mapSessionLoadError(err, sessionID)
	}
	return h.deliverSessionInputChanges(w, r, session, changes, request)
}

func (h *Handler) addResourceRoute(w http.ResponseWriter, r *http.Request) error {
	sessionID := chi.URLParam(r, "session_id")

	session, err := h.authorizeSession(r, sessionID, sessionAccessManageResources)
	if err != nil {
		return err
	}
	body, err := httpapi.DecodeObjectBodyAs[sessionResourceRequest](w, r, maxSessionBodySize)
	if err != nil {
		return invalidRequest(err)
	}
	resourceType, err := parseRequiredRawString(body.Type, "type")
	if err != nil {
		return invalidRequest(err)
	}
	if resourceType == sessionresource.GitRepositoryType {
		return invalidRequest(errors.New("git repositories must be bound when creating the session"))
	}
	if resourceType == sessionresource.MemoryStoreType {
		return invalidRequest(errors.New("memory stores must be bound when creating the session"))
	}
	existing, err := h.db.ListSessionResources(r.Context(), session.WorkspaceUUID, session.ExternalID)
	if err != nil {
		return internalError("Could not list resources", fmt.Errorf("list session %q resources: %w", sessionID, err))
	}
	resource, err := h.resourceFromRequest(r, session, body, time.Now().UTC(), observeSessionMemoryResources(existing))
	if err != nil {
		return mapResourceBuildError(err)
	}
	if resourceType == sessionresource.FileType {
		env, err := h.db.GetEnvironment(r.Context(), session.WorkspaceUUID, session.EnvironmentExternalID)
		if err != nil {
			return resourceEnvironmentLoadError(session.EnvironmentExternalID, err)
		}
		if err := validateEnvironmentSessionResources(env, []normalizedSessionResource{resource}); err != nil {
			return err
		}
	}
	resourceInput, err := sessionResourceWriteInput(resource)
	if err != nil {
		return mapResourceBuildError(err)
	}
	created, err := h.db.CreateSessionResource(
		r.Context(),
		resourceInput,
	)
	if err != nil {
		return mapSessionLoadError(err, sessionID)
	}
	httpapi.WriteJSON(w, http.StatusOK, responseFromResource(created))
	return nil
}

func (h *Handler) listResourcesRoute(w http.ResponseWriter, r *http.Request) error {
	sessionID := chi.URLParam(r, "session_id")

	session, err := h.authorizeSession(r, sessionID, sessionAccessRead)
	if err != nil {
		return err
	}
	resources, err := h.db.ListSessionResources(r.Context(), session.WorkspaceUUID, session.ExternalID)
	if err != nil {
		return internalError("Could not list resources", fmt.Errorf("list session %q resources: %w", sessionID, err))
	}
	data := resourcesToResponses(resources)
	httpapi.WriteJSON(w, http.StatusOK, pageResponse[json.RawMessage]{Data: data})
	return nil
}

func (h *Handler) retrieveResourceRoute(w http.ResponseWriter, r *http.Request) error {
	sessionID := chi.URLParam(r, "session_id")
	resourceID := chi.URLParam(r, "resource_id")
	session, err := h.authorizeSession(r, sessionID, sessionAccessRead)
	if err != nil {
		return err
	}

	resource, err := h.db.GetSessionResource(r.Context(), session.WorkspaceUUID, session.ExternalID, resourceID)
	if err != nil {
		return mapResourceLoadError(err, resourceID)
	}
	httpapi.WriteJSON(w, http.StatusOK, responseFromResource(resource))
	return nil
}

func (h *Handler) updateResourceRoute(w http.ResponseWriter, r *http.Request) error {
	sessionID := chi.URLParam(r, "session_id")
	resourceID := chi.URLParam(r, "resource_id")
	session, err := h.authorizeSession(r, sessionID, sessionAccessManageResources)
	if err != nil {
		return err
	}

	current, err := h.db.GetSessionResource(r.Context(), session.WorkspaceUUID, session.ExternalID, resourceID)
	if err != nil {
		return mapResourceLoadError(err, resourceID)
	}
	if current.ResourceType != "github_repository" {
		return invalidRequest(errors.New("only github_repository resources can be updated"))
	}
	body, err := httpapi.DecodeObjectBodyAs[sessionResourceUpdateRequest](w, r, maxSessionBodySize)
	if err != nil {
		return invalidRequest(err)
	}
	// An explicit empty string or null clears the token; an omitted field is rejected.
	if len(body.AuthorizationToken) == 0 {
		return gitTokenUpdateRequiredError()
	}
	token, err := sessionresource.ParseGitTokenInput(body.AuthorizationToken)
	if err != nil {
		return invalidRequest(err)
	}
	secret, err := sessionresource.EncryptGitToken(r.Context(), h.secretService, secrets.ResourceBinding{OrganizationUUID: session.OrganizationUUID, WorkspaceUUID: session.WorkspaceUUID}, token)
	if err != nil {
		return mapResourceBuildError(err)
	}
	updated, err := h.db.UpdateSessionGitHubRepositorySecret(r.Context(), session.WorkspaceUUID, session.ExternalID, resourceID, secret)
	if err != nil {
		return mapResourceLoadError(err, resourceID)
	}
	httpapi.WriteJSON(w, http.StatusOK, responseFromResource(updated))
	return nil
}

func (h *Handler) deleteResourceRoute(w http.ResponseWriter, r *http.Request) error {
	sessionID := chi.URLParam(r, "session_id")
	resourceID := chi.URLParam(r, "resource_id")
	session, err := h.authorizeSession(r, sessionID, sessionAccessManageResources)
	if err != nil {
		return err
	}

	resource, err := h.db.GetSessionResource(r.Context(), session.WorkspaceUUID, session.ExternalID, resourceID)
	if err != nil {
		return mapResourceLoadError(err, resourceID)
	}
	if resource.ResourceType == sessionresource.GitRepositoryType {
		return invalidRequest(errors.New("git repositories cannot be removed from a session"))
	}
	if resource.ResourceType == sessionresource.MemoryStoreType {
		return invalidRequest(errors.New("memory stores cannot be removed from a session"))
	}
	if err := h.db.DeleteSessionResource(r.Context(), session.WorkspaceUUID, session.ExternalID, resourceID); err != nil {
		if errors.Is(err, db.ErrInvalidState) {
			return mapSessionLoadError(err, sessionID)
		}
		return mapResourceLoadError(err, resourceID)
	}
	httpapi.WriteJSON(w, http.StatusOK, deleteResponse{ID: resourceID, Type: "session_resource_deleted"})
	return nil
}

func (h *Handler) listThreadsRoute(w http.ResponseWriter, r *http.Request) error {
	sessionID := chi.URLParam(r, "session_id")

	session, err := h.authorizeSession(r, sessionID, sessionAccessRead)
	if err != nil {
		return err
	}
	if _, err := h.ensurePrimarySessionThread(r.Context(), session); err != nil {
		return internalError("Could not list threads", fmt.Errorf("ensure primary thread for session %q: %w", sessionID, err))
	}
	params, err := parseThreadListParams(r, session)
	if err != nil {
		return invalidRequest(err)
	}
	records, hasMore, err := h.db.ListSessionThreadsPage(r.Context(), params)
	if err != nil {
		return internalError("Could not list threads", fmt.Errorf("list session %q threads: %w", sessionID, err))
	}
	data := make([]threadResponse, 0, len(records))
	for _, thread := range records {
		// Stored usage projection, no per-row aggregation on the list path.
		data = append(data, responseFromThread(thread))
	}
	var nextPage *string
	if hasMore && len(records) > 0 {
		value := encodeThreadCursor(records[len(records)-1])
		nextPage = &value
	}
	httpapi.WriteJSON(w, http.StatusOK, pageResponse[threadResponse]{Data: data, NextPage: nextPage})
	return nil
}

func (h *Handler) retrieveThreadRoute(w http.ResponseWriter, r *http.Request) error {
	sessionID := chi.URLParam(r, "session_id")
	threadID := chi.URLParam(r, "thread_id")
	session, err := h.authorizeSession(r, sessionID, sessionAccessRead)
	if err != nil {
		return err
	}

	thread, err := h.db.GetSessionThread(r.Context(), session.WorkspaceUUID, session.ExternalID, threadID)
	if err != nil {
		return mapThreadLoadError(err, threadID)
	}
	response, err := h.responseFromThreadWithUsage(r.Context(), session.WorkspaceUUID, session.ExternalID, thread)
	if err != nil {
		return internalError("Could not retrieve thread", fmt.Errorf("load thread %q response: %w", threadID, err))
	}
	httpapi.WriteJSON(w, http.StatusOK, response)
	return nil
}

func (h *Handler) archiveThreadRoute(w http.ResponseWriter, r *http.Request) error {
	principal, err := requireSessionManager(r)
	if err != nil {
		return err
	}
	sessionID := chi.URLParam(r, "session_id")
	threadID := chi.URLParam(r, "thread_id")

	session, found, err := h.db.GetSession(r.Context(), principal.WorkspaceUUID, sessionID)
	if err != nil {
		return mapSessionLoadError(err, sessionID)
	}
	if !found {
		return mapSessionLoadError(db.ErrNotFound, sessionID)
	}
	thread, removal, changed, err := h.db.ArchiveSessionThread(r.Context(), principal.WorkspaceUUID, session.ExternalID, threadID)
	if err != nil {
		return mapThreadLoadError(err, threadID)
	}
	h.finishSessionRemoval(r.Context(), removal)
	if changed && thread.ParentThreadUUID != nil && len(removal.StatusEvents) == 0 {
		h.enqueuePrincipalWebhook(r.Context(), principal, "session.thread_terminated", session.ExternalID, &thread.ExternalID, *thread.ArchivedAt)
	}
	httpapi.WriteJSON(w, http.StatusOK, responseFromThread(thread))
	return nil
}
