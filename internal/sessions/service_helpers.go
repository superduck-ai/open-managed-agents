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

	"github.com/superduck-ai/open-managed-agents/internal/agentsnapshot"
	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/common/jsonx"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/eventpayload"
	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
	"github.com/superduck-ai/open-managed-agents/internal/ids"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
	"github.com/superduck-ai/open-managed-agents/internal/sandboxmount"
	"github.com/superduck-ai/open-managed-agents/internal/secrets"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/open-managed-agents/internal/sessionresource"
)

type agentVersionReader interface {
	GetAgent(ctx context.Context, workspaceUUID, externalID string) (db.Agent, error)
	GetAgentVersion(ctx context.Context, workspaceUUID, externalID string, version int) (db.Agent, error)
}

func (h *Handler) resolveAgent(r *http.Request, principal auth.Principal, raw json.RawMessage) (db.Agent, json.RawMessage, error) {
	agent, effective, err := resolveAgentConfig(r.Context(), h.db, principal.WorkspaceUUID, raw, h.applySessionModelOverrideForPrincipal(r, principal))
	if err != nil {
		return db.Agent{}, nil, err
	}
	snapshot, err := agentsnapshot.Resolve(r.Context(), h.db, effective)
	if err != nil {
		return db.Agent{}, nil, err
	}
	return agent, snapshot, nil
}

func (h *Handler) applySessionModelOverrideForPrincipal(r *http.Request, principal auth.Principal) func(db.Agent, json.RawMessage) (db.Agent, error) {
	return func(agent db.Agent, modelOverride json.RawMessage) (db.Agent, error) {
		return h.applySessionModelOverride(r, principal, agent, modelOverride)
	}
}

func resolveAgentConfig(
	ctx context.Context,
	reader agentVersionReader,
	workspaceUUID string,
	raw json.RawMessage,
	applyModelOverride func(db.Agent, json.RawMessage) (db.Agent, error),
) (db.Agent, db.Agent, error) {
	if len(raw) == 0 || httpapi.IsJSONNull(raw) {
		return db.Agent{}, db.Agent{}, errors.New("agent is required")
	}
	var agentID string
	var version int
	var modelOverride json.RawMessage
	var systemOverride json.RawMessage
	var toolsOverride json.RawMessage
	var mcpServersOverride json.RawMessage
	var skillsOverride json.RawMessage
	if json.Unmarshal(raw, &agentID) != nil {
		var object sessionAgentReference
		if err := json.Unmarshal(raw, &object); err != nil {
			return db.Agent{}, db.Agent{}, errors.New("agent must be a string or object")
		}
		if err := object.validateType(); err != nil {
			return db.Agent{}, db.Agent{}, err
		}
		if object.Type == "agent_with_overrides" {
			modelOverride = object.Model
			systemOverride = object.System
			toolsOverride = object.Tools
			mcpServersOverride = object.MCPServers
			skillsOverride = object.Skills
		}
		agentID = object.ID
		if object.Version != nil {
			version = *object.Version
			if version < 1 {
				return db.Agent{}, db.Agent{}, errors.New("agent.version must be at least 1")
			}
		}
	}
	if strings.TrimSpace(agentID) == "" {
		return db.Agent{}, db.Agent{}, errors.New("agent id must be non-empty")
	}
	current, err := reader.GetAgent(ctx, workspaceUUID, agentID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return db.Agent{}, db.Agent{}, errors.New("agent not found")
		}
		return db.Agent{}, db.Agent{}, err
	}
	if current.ArchivedAt != nil {
		return db.Agent{}, db.Agent{}, errors.New("agent must not be archived")
	}
	agent := current
	if version > 0 {
		agent, err = reader.GetAgentVersion(ctx, workspaceUUID, agentID, version)
		if err != nil {
			if errors.Is(err, db.ErrNotFound) {
				return db.Agent{}, db.Agent{}, errors.New("agent not found")
			}
			return db.Agent{}, db.Agent{}, err
		}
	}
	effective, err := applyModelOverride(agent, modelOverride)
	if err != nil {
		return db.Agent{}, db.Agent{}, err
	}
	effective, err = applySessionSystemOverride(effective, systemOverride)
	if err != nil {
		return db.Agent{}, db.Agent{}, err
	}
	effective, err = applySessionConfigurationOverrides(effective, toolsOverride, mcpServersOverride, skillsOverride)
	if err != nil {
		return db.Agent{}, db.Agent{}, err
	}
	return agent, effective, nil
}

func (h *Handler) normalizeVaultIDs(r *http.Request, principal auth.Principal, raw json.RawMessage) ([]string, error) {
	ids, err := parseSessionVaultIDs(raw)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		vault, err := h.db.GetVault(r.Context(), principal.WorkspaceUUID, id)
		if err != nil {
			if errors.Is(err, db.ErrNotFound) {
				return nil, vaultNotFound(id, err)
			}
			return nil, internalError("Could not validate Vault binding", err)
		}
		if vault.ArchivedAt != nil {
			return nil, fmt.Errorf("vault is archived: %s", id)
		}
	}
	return ids, nil
}

func parseSessionVaultIDs(raw json.RawMessage) ([]string, error) {
	if httpapi.IsJSONNull(raw) {
		return []string{}, nil
	}
	var ids []string
	if err := json.Unmarshal(raw, &ids); err != nil {
		return nil, errors.New("vault_ids must be an array of strings")
	}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if strings.TrimSpace(id) == "" {
			return nil, errors.New("vault_ids must contain non-empty strings")
		}
		if seen[id] {
			return nil, fmt.Errorf("Duplicate vault_id '%s'.", id)
		}
		seen[id] = true
	}
	return ids, nil
}

func (h *Handler) resourcesFromCreate(
	r *http.Request,
	principal auth.Principal,
	sessionID string,
	raw json.RawMessage,
	now time.Time,
) ([]normalizedSessionResource, error) {
	if len(raw) == 0 || httpapi.IsJSONNull(raw) {
		return nil, nil
	}
	var items []sessionResourceRequest
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, errors.New("resources must be an array")
	}
	if len(items) > sessioncontract.MaxResources {
		return nil, fmt.Errorf("resources may contain at most %d entries", sessioncontract.MaxResources)
	}
	resources := make([]normalizedSessionResource, 0, len(items))
	session := db.Session{
		ExternalID:       sessionID,
		OrganizationUUID: principal.OrganizationUUID,
		WorkspaceUUID:    principal.WorkspaceUUID,
	}
	attachSet := sessionresource.NewMemoryAttachSet()
	for i := range items {
		resource, err := h.resourceFromRequest(r, session, &items[i], now, attachSet)
		if err != nil {
			return nil, err
		}
		resources = append(resources, resource)
	}
	if err := validateNormalizedSessionResources(resources); err != nil {
		return nil, err
	}
	return resources, nil
}

func (h *Handler) resourceFromRequest(
	r *http.Request,
	session db.Session,
	body *sessionResourceRequest,
	now time.Time,
	attachSet *sessionresource.MemoryAttachSet,
) (normalizedSessionResource, error) {
	resourceType, err := parseRequiredRawString(body.Type, "type")
	if err != nil {
		return normalizedSessionResource{}, err
	}
	resourceID, err := ids.New("sesrsc_")
	if err != nil {
		return normalizedSessionResource{}, err
	}
	var githubRepository *db.SessionResourceGitHubRepository
	var memoryStore *db.SessionResourceMemoryStore
	var secret json.RawMessage
	var normalizedFileSpec *sessionresource.FileSpec
	var gitSpec *sessionresource.GitRepositorySpec
	switch resourceType {
	case sessionresource.FileType:
		fileID, err := sessionresource.ParseFileID(body.FileID)
		if err != nil {
			return normalizedSessionResource{}, err
		}
		if _, err := h.db.GetFile(r.Context(), session.WorkspaceUUID, fileID); err != nil {
			if errors.Is(err, db.ErrNotFound) {
				return normalizedSessionResource{}, db.ErrFileReferenceNotFound
			}
			return normalizedSessionResource{}, err
		}
		fileSpec, err := sessionresource.NormalizeFileSpec(
			fileID,
			body.Source,
			body.MountPath,
		)
		if err != nil {
			return normalizedSessionResource{}, err
		}
		normalizedFileSpec = &fileSpec
	case sessionresource.GitRepositoryType:
		spec, err := sessionresource.NormalizeGitRepositorySpec(body.URL, body.MountPath, body.Checkout)
		if err != nil {
			return normalizedSessionResource{}, err
		}
		token, err := sessionresource.ParseGitTokenInput(body.AuthorizationToken)
		if err != nil {
			return normalizedSessionResource{}, err
		}
		secret, err = sessionresource.EncryptGitToken(r.Context(), h.secretService, secrets.ResourceBinding{
			OrganizationUUID: session.OrganizationUUID, WorkspaceUUID: session.WorkspaceUUID,
		}, token)
		if err != nil {
			return normalizedSessionResource{}, err
		}
		githubRepository = &db.SessionResourceGitHubRepository{URL: spec.URL, MountPath: spec.MountPath, Checkout: spec.Checkout}

		gitSpec = &spec
	case sessionresource.MemoryStoreType:
		fields, err := h.memoryStorePayload(r.Context(), session, body, attachSet, resourceID)
		if err != nil {
			return normalizedSessionResource{}, err
		}
		memoryStore = &db.SessionResourceMemoryStore{ExternalID: fields.MemoryStoreID, Access: new(string(fields.Access)), Description: new(fields.Description), Instructions: new(fields.Instructions), MountPath: new(fields.MountPath), Name: new(fields.Name)}
	default:
		return normalizedSessionResource{}, errors.New("resource type must be file, github_repository, or memory_store")
	}
	return normalizedSessionResource{
		resource: db.SessionResource{
			UUID:              uuid.NewV4().String(),
			ExternalID:        resourceID,
			OrganizationUUID:  session.OrganizationUUID,
			WorkspaceUUID:     session.WorkspaceUUID,
			SessionExternalID: session.ExternalID,
			ResourceType:      resourceType,
			GitHubRepository:  githubRepository,
			MemoryStore:       memoryStore,
			SecretPayload:     secret,
			CreatedAt:         now,
			UpdatedAt:         now,
		},
		fileSpec: normalizedFileSpec,
		gitSpec:  gitSpec,
	}, nil
}

func normalizeInputEvent(
	session db.Session,
	raw json.RawMessage,
	now time.Time,
) (db.SessionEvent, json.RawMessage, bool, error) {
	now = eventTime(now)
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return db.SessionEvent{}, nil, false, errors.New("event must be an object")
	}
	eventType, _ := payload["type"].(string)
	if !allowedPublicEventType(eventType) {
		return db.SessionEvent{}, nil, false, errors.New("event type is not accepted by this endpoint")
	}
	if err := validatePublicInputEvent(eventType, payload); err != nil {
		return db.SessionEvent{}, nil, false, err
	}
	if session.ExecutionRuntime == sessioncontract.CloudHarnessRuntime && eventType == "user.message" {
		if payload["subscription_event"] != nil {
			return db.SessionEvent{}, nil, false, errors.New("cloud harness does not accept subscription events")
		}
		var harnessPayload struct {
			Metadata json.RawMessage `json:"metadata"`
		}
		if err := json.Unmarshal(raw, &harnessPayload); err != nil {
			return db.SessionEvent{}, nil, false, err
		}
		if len(harnessPayload.Metadata) > 0 {
			payload["metadata"] = harnessPayload.Metadata
		}
	}
	eventID, err := ids.New("sevt_")
	if err != nil {
		return db.SessionEvent{}, nil, false, err
	}
	payload["id"] = eventID
	payload["processed_at"] = formatEventTime(now)
	processedAt := now
	if eventType == "user.message" || eventType == "user.tool_confirmation" {
		payload["processed_at"] = nil
		processedAt = time.Time{}
	}
	delete(payload, "created_at")
	delete(payload, "received_at")
	delete(payload, eventpayload.TraceContextKey)
	var threadExternalID *string
	if value, ok := payload["session_thread_id"].(string); ok && strings.TrimSpace(value) != "" {
		value = strings.TrimSpace(value)
		threadExternalID = &value
	}
	outcomesChanged := false
	if eventType == "user.define_outcome" {
		outcomeID, _ := payload["outcome_id"].(string)
		if outcomeID == "" {
			outcomeID, err = ids.New("outc_")
			if err != nil {
				return db.SessionEvent{}, nil, false, err
			}
			payload["outcome_id"] = outcomeID
		}
		maxIterations := 3
		if rawMax, ok := payload["max_iterations"].(float64); ok && rawMax > 0 {
			maxIterations = int(rawMax)
		}
		if maxIterations > 20 {
			return db.SessionEvent{}, nil, false, errors.New("max_iterations must be at most 20")
		}
		payload["max_iterations"] = maxIterations
		outcomes, err := appendOutcomeEvaluation(session.OutcomeEvaluations, outcomeID, maxIterations, now)
		if err != nil {
			return db.SessionEvent{}, nil, false, err
		}
		session.OutcomeEvaluations = outcomes
		outcomesChanged = true
	}
	payloadRaw, err := httpapi.MarshalRaw(payload)
	if err != nil {
		return db.SessionEvent{}, nil, false, err
	}
	return db.SessionEvent{
		UUID:              uuid.NewV4().String(),
		ExternalID:        eventID,
		OrganizationUUID:  session.OrganizationUUID,
		WorkspaceUUID:     session.WorkspaceUUID,
		SessionUUID:       session.UUID,
		SessionExternalID: session.ExternalID,
		ThreadExternalID:  threadExternalID,
		EventType:         eventType,
		Payload:           payloadRaw,
		ProcessedAt:       processedAt,
		CreatedAt:         now,
	}, session.OutcomeEvaluations, outcomesChanged, nil
}

func allowedPublicEventType(eventType string) bool {
	return maevents.IsClientInput(eventType)
}

func validatePublicInputEvent(eventType string, payload map[string]any) error {
	var err error
	switch eventType {
	case "user.message":
		err = validateUserMessageContent(payload)
		if err == nil {
			err = validateMessageMedia(payload)
		}
	case "system.message":
		err = validateContentBlocks(payload, "content", true)
	case "user.interrupt":
		return nil
	case "user.tool_confirmation":
		err = validateToolConfirmationPayload(payload)
	case "user.tool_result":
		err = validateToolResultPayload(payload, "tool_use_id")
	case "user.custom_tool_result":
		err = validateToolResultPayload(payload, "custom_tool_use_id")
	case "user.define_outcome":
		err = validateDefineOutcomePayload(payload)
	}
	if err != nil {
		return err
	}
	return validateSessionThreadIDPayload(payload)
}

func validateUserMessageContent(payload map[string]any) error {
	if err := validateContentBlocks(payload, "content", true); err != nil {
		return err
	}
	for _, item := range payload["content"].([]any) {
		block := item.(map[string]any)
		if block["type"] == "text" && strings.TrimSpace(block["text"].(string)) == "" {
			return errors.New("content text must be non-empty and not whitespace-only")
		}
	}
	return nil
}

func validateToolConfirmationPayload(payload map[string]any) error {
	if requiredStringValue(payload, "tool_use_id") == "" {
		return errors.New("tool_use_id is required")
	}
	result := requiredStringValue(payload, "result")
	if result != "allow" && result != "deny" {
		return errors.New("result must be allow or deny")
	}
	if _, ok := payload["deny_message"]; ok {
		if _, ok := payload["deny_message"].(string); !ok && payload["deny_message"] != nil {
			return errors.New("deny_message must be a string")
		}
	}
	if _, ok := payload["updated_input"]; ok {
		return errors.New("updated_input is not supported on user.tool_confirmation")
	}
	if _, ok := payload["answers"]; ok {
		return errors.New("answers is not supported on user.tool_confirmation")
	}
	return nil
}

func validateToolResultPayload(payload map[string]any, idField string) error {
	if requiredStringValue(payload, idField) == "" {
		return fmt.Errorf("%s is required", idField)
	}
	return validateContentBlocks(payload, "content", false)
}

func validateDefineOutcomePayload(payload map[string]any) error {
	if requiredStringValue(payload, "description") == "" {
		return errors.New("description is required")
	}
	rubric, ok := payload["rubric"]
	if !ok || rubric == nil {
		return errors.New("rubric is required")
	}
	if rubricText, ok := rubric.(string); ok && strings.TrimSpace(rubricText) == "" {
		return errors.New("rubric is required")
	}
	if rawMax, ok := payload["max_iterations"]; ok && rawMax != nil {
		max, ok := rawMax.(float64)
		if !ok || max < 1 || max != float64(int(max)) {
			return errors.New("max_iterations must be a positive integer")
		}
	}
	return nil
}

func validateSessionThreadIDPayload(payload map[string]any) error {
	if value, ok := payload["session_thread_id"]; ok && value != nil {
		threadID, ok := value.(string)
		if !ok || strings.TrimSpace(threadID) == "" {
			return errors.New("session_thread_id must be a non-empty string")
		}
	}
	return nil
}

func validateContentBlocks(payload map[string]any, field string, required bool) error {
	value, ok := payload[field]
	if !ok || value == nil {
		if required {
			return fmt.Errorf("%s is required", field)
		}
		return nil
	}
	items, ok := value.([]any)
	if !ok {
		return fmt.Errorf("%s must be an array", field)
	}
	if required && len(items) == 0 {
		return fmt.Errorf("%s must contain at least one item", field)
	}
	if len(items) > 1000 {
		return fmt.Errorf("%s may contain at most 1000 items", field)
	}
	for _, item := range items {
		block, ok := item.(map[string]any)
		if !ok {
			return fmt.Errorf("%s items must be objects", field)
		}
		switch block["type"] {
		case "text":
			text, ok := block["text"].(string)
			if !ok || text == "" {
				return fmt.Errorf("%s text must be non-empty", field)
			}
		case "image", "document":
			if err := validateContentSource(block); err != nil {
				return fmt.Errorf("%s %w", field, err)
			}
		case "search_result":
			if required {
				return fmt.Errorf("%s item type is not accepted", field)
			}
		default:
			return fmt.Errorf("%s item type is not accepted", field)
		}
	}
	return nil
}

func validateContentSource(block map[string]any) error {
	source, ok := block["source"].(map[string]any)
	if !ok {
		return errors.New("source is required")
	}
	switch source["type"] {
	case "base64":
		if requiredStringValue(source, "data") != "" && requiredStringValue(source, "media_type") != "" {
			return nil
		}
	case "url":
		if requiredStringValue(source, "url") != "" {
			return nil
		}
	case "file":
		if requiredStringValue(source, "file_id") != "" {
			return nil
		}
	case "text":
		if block["type"] == "document" && requiredStringValue(source, "data") != "" && source["media_type"] == "text/plain" {
			return nil
		}
	}
	return errors.New("source is invalid")
}

func requiredStringValue(payload map[string]any, field string) string {
	value, _ := payload[field].(string)
	return strings.TrimSpace(value)
}

func appendOutcomeEvaluation(raw json.RawMessage, outcomeID string, maxIterations int, now time.Time) (json.RawMessage, error) {
	var outcomes []map[string]any
	if len(raw) > 0 && !httpapi.IsJSONNull(raw) {
		if err := json.Unmarshal(raw, &outcomes); err != nil {
			return nil, errors.New("stored outcome evaluations are invalid")
		}
	}
	outcomes = append(outcomes, map[string]any{
		"id":             outcomeID,
		"outcome_id":     outcomeID,
		"max_iterations": maxIterations,
		"status":         "pending",
		"type":           "outcome_evaluation",
		"updated_at":     now.Format(time.RFC3339),
	})
	return httpapi.MarshalRaw(outcomes)
}

// responseFromSession renders a session API response. refreshUsage controls
// whether the live usage aggregate is recomputed: single-session reads pass
// true for freshness, list routes pass false to avoid a per-row aggregation
// over session_events (the stored usage projection is kept fresh by budget
// enforcement after every persisted batch).
func (h *Handler) responseFromCreatedSession(r *http.Request, session db.Session, noResources bool) (sessionResponse, error) {
	var resources []db.SessionResource
	if !noResources {
		loaded, err := h.db.ListSessionResources(r.Context(), session.WorkspaceUUID, session.ExternalID)
		if err != nil {
			return sessionResponse{}, err
		}
		resources = loaded
	}
	return buildSessionResponse(session, resources, sessionUsageJSON(db.SessionUsageTotals{}, session.Budget)), nil
}

func (h *Handler) responseFromSession(r *http.Request, session db.Session, refreshUsage bool) (sessionResponse, error) {
	resources, err := h.db.ListSessionResources(r.Context(), session.WorkspaceUUID, session.ExternalID)
	if err != nil {
		return sessionResponse{}, err
	}
	usage := httpapi.RawOr(session.Usage, `{}`)
	if refreshUsage {
		totals, err := h.db.SumSessionUsageTotals(r.Context(), session.WorkspaceUUID, session.ExternalID)
		if err != nil {
			return sessionResponse{}, fmt.Errorf("sum session usage: %w", err)
		}
		usage = sessionUsageJSON(totals, session.Budget)
	}
	return buildSessionResponse(session, resources, usage), nil
}

func buildSessionResponse(session db.Session, resources []db.SessionResource, usage json.RawMessage) sessionResponse {
	return sessionResponse{
		ID:                 session.ExternalID,
		Agent:              httpapi.RawOr(session.AgentSnapshot, `{}`),
		ArchivedAt:         httpapi.OptionalTime(session.ArchivedAt),
		Budget:             jsonx.Default(session.Budget, "null"),
		CreatedAt:          httpapi.FormatTime(session.CreatedAt),
		DeploymentID:       session.DeploymentID,
		EnvironmentID:      session.EnvironmentExternalID,
		ExecutionRuntime:   session.ExecutionRuntime,
		Metadata:           httpapi.RawOr(session.Metadata, `{}`),
		OutcomeEvaluations: httpapi.RawOr(session.OutcomeEvaluations, `[]`),
		Resources:          resourcesToResponses(resources),
		Stats:              httpapi.RawOr(session.Stats, `{}`),
		Status:             session.Status,
		Title:              session.Title,
		Type:               "session",
		UpdatedAt:          httpapi.FormatTime(session.UpdatedAt),
		Usage:              usage,
		VaultIDs:           append([]string{}, session.VaultIDs...),
	}
}

func responseFromThread(thread db.SessionThread) threadResponse {
	return threadResponse{
		ID:             thread.ExternalID,
		Agent:          httpapi.RawOr(thread.AgentSnapshot, `{}`),
		ArchivedAt:     httpapi.OptionalTime(thread.ArchivedAt),
		CreatedAt:      httpapi.FormatTime(thread.CreatedAt),
		ParentThreadID: thread.ParentThreadExternalID,
		SessionID:      thread.SessionExternalID,
		Stats:          threadMetricResponse(thread.Stats, thread.StatsInitialized),
		Status:         thread.Status,
		Type:           "session_thread",
		UpdatedAt:      httpapi.FormatTime(thread.UpdatedAt),
		Usage:          threadMetricResponse(thread.Usage, thread.UsageInitialized),
	}
}

func (h *Handler) responseFromThreadWithUsage(ctx context.Context, workspaceUUID, sessionExternalID string, thread db.SessionThread) (threadResponse, error) {
	response := responseFromThread(thread)
	if !thread.UsageInitialized {
		return response, nil
	}
	totals, err := h.db.SumSessionThreadUsageTotals(ctx, workspaceUUID, sessionExternalID, thread.ExternalID)
	if err != nil {
		return threadResponse{}, fmt.Errorf("sum session thread usage: %w", err)
	}
	response.Usage = sessionUsageJSON(totals, nil)
	return response, nil
}

func resourcesToResponses(resources []db.SessionResource) []json.RawMessage {
	data := make([]json.RawMessage, 0, len(resources))
	for _, resource := range resources {
		data = append(data, responseFromResource(resource))
	}
	return data
}

func responseFromResource(resource db.SessionResource) json.RawMessage {
	payload := map[string]any{"id": resource.ExternalID, "type": resource.ResourceType}
	switch {
	case resource.ResourceType == sessionresource.FileType && resource.File != nil:
		payload = map[string]any{
			"file_id":    resource.File.FileID,
			"mount_path": sandboxmount.SandboxPath(resource.File.NamespacePath),
		}
	case resource.ResourceType == "github_repository" && resource.GitHubRepository != nil:
		payload["url"] = resource.GitHubRepository.URL
		payload["mount_path"] = resource.GitHubRepository.MountPath
		if resource.GitHubRepository.Checkout != nil {
			payload["checkout"] = resource.GitHubRepository.Checkout
		}
	case resource.ResourceType == "memory_store" && resource.MemoryStore != nil:
		payload["memory_store_id"] = resource.MemoryStore.ExternalID
		setOptionalResourceField(payload, "access", resource.MemoryStore.Access)
		setOptionalResourceField(payload, "description", resource.MemoryStore.Description)
		setOptionalResourceField(payload, "instructions", resource.MemoryStore.Instructions)
		setOptionalResourceField(payload, "mount_path", resource.MemoryStore.MountPath)
		setOptionalResourceField(payload, "name", resource.MemoryStore.Name)
	}
	payload["id"] = resource.ExternalID
	payload["type"] = resource.ResourceType
	payload["created_at"] = httpapi.FormatTime(resource.CreatedAt)
	payload["updated_at"] = httpapi.FormatTime(resource.UpdatedAt)
	raw, _ := json.Marshal(payload)
	return raw
}

func setOptionalResourceField(payload map[string]any, name string, value *string) {
	if value != nil {
		payload[name] = *value
	}
}

func threadMetricResponse(raw json.RawMessage, initialized bool) json.RawMessage {
	if !initialized {
		return json.RawMessage(`null`)
	}
	return httpapi.RawOr(raw, `{}`)
}
