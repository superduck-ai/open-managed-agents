package agents

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/common/jsonx"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/deployments"
	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
	"github.com/superduck-ai/open-managed-agents/internal/ids"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
	"github.com/superduck-ai/open-managed-agents/internal/mcpnames"
	"github.com/superduck-ai/open-managed-agents/internal/modelcaps"
	"github.com/superduck-ai/open-managed-agents/internal/sessionports"
	skillsapi "github.com/superduck-ai/open-managed-agents/internal/skills"
	"github.com/superduck-ai/open-managed-agents/internal/webtools"

	"github.com/go-chi/chi/v5"
	"github.com/google/jsonschema-go/jsonschema"
)

const (
	maxAgentBodySize                         = 4 << 20
	maxQuickstartPackageMetadataBytes        = 1 << 20
	quickstartEnvironmentPackagesMetadataKey = "quickstart_environment_packages"
)

var (
	customToolNamePattern   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	mcpToolNamePattern      = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
	reservedCustomToolNames = map[string]struct{}{
		"bash": {}, "read": {}, "write": {}, "edit": {}, "multiedit": {}, "glob": {}, "grep": {},
		"web_search": {}, "websearch": {}, "web_fetch": {}, "webfetch": {},
		"ask_user_question": {}, "askuserquestion": {}, sessionports.ToolName: {},
		"requestoauth": {}, "request_oauth": {}, "run_code": {}, "skill": {}, "subagent": {},
		"list_agents": {}, "send_message": {}, "interrupt_agent": {}, "list_subagent_models": {}, "todo_write": {},
	}
)

type Handler struct {
	webhooks          webhookEnqueuer
	db                *db.DB
	deployments       *deployments.Store
	modelCapabilities *modelcaps.Store
	errorAdapter      *httpapi.ErrorAdapter
	router            chi.Router
}

type agentResponse struct {
	ID          string          `json:"id"`
	ArchivedAt  *string         `json:"archived_at"`
	CreatedAt   string          `json:"created_at"`
	Description *string         `json:"description"`
	MCPServers  json.RawMessage `json:"mcp_servers"`
	Metadata    json.RawMessage `json:"metadata"`
	Model       json.RawMessage `json:"model"`
	Multiagent  json.RawMessage `json:"multiagent"`
	Name        string          `json:"name"`
	Skills      json.RawMessage `json:"skills"`
	System      *string         `json:"system"`
	Tools       json.RawMessage `json:"tools"`
	Type        string          `json:"type"`
	UpdatedAt   string          `json:"updated_at"`
	Version     int             `json:"version"`
}

type pageResponse struct {
	Data     []agentResponse `json:"data"`
	NextPage *string         `json:"next_page"`
}

type searchRequest struct {
	Name            string  `json:"name"`
	Limit           *int    `json:"limit"`
	IncludeArchived *bool   `json:"include_archived"`
	Page            *string `json:"page"`
}

type agentMutationRequest struct {
	Name        json.RawMessage `json:"name"`
	Description json.RawMessage `json:"description"`
	System      json.RawMessage `json:"system"`
	Model       json.RawMessage `json:"model"`
	MCPServers  json.RawMessage `json:"mcp_servers"`
	Metadata    json.RawMessage `json:"metadata"`
	Multiagent  json.RawMessage `json:"multiagent"`
	Skills      json.RawMessage `json:"skills"`
	Tools       json.RawMessage `json:"tools"`
	Version     json.RawMessage `json:"version"`
}

type agentState struct {
	Name        string
	Description *string
	System      *string
	Model       json.RawMessage
	MCPServers  json.RawMessage
	Metadata    json.RawMessage
	Multiagent  json.RawMessage
	Skills      json.RawMessage
	Tools       json.RawMessage
}

type agentReference struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Version int    `json:"version"`
}

func NewHandler(database *db.DB, deploymentStore *deployments.Store, logger *slog.Logger) *Handler {
	logger = logging.LoggerOrDefault(logger)
	h := &Handler{db: database, deployments: deploymentStore, errorAdapter: httpapi.NewErrorAdapter(logger)}
	wrap := h.errorAdapter.Wrap
	router := chi.NewRouter()
	router.NotFound(wrap(h.notFound))
	router.MethodNotAllowed(wrap(h.notFound))
	router.Post("/", wrap(h.create))
	router.Get("/", wrap(h.list))
	router.Get("/{agent_id}", wrap(h.retrieveRoute))
	router.Post("/{agent_id}", wrap(h.updateRoute))
	router.Post("/{agent_id}/archive", wrap(h.archiveRoute))
	router.Get("/{agent_id}/versions", wrap(h.versionsRoute))
	h.router = router
	return h
}

func (h *Handler) WithModelCapabilities(capabilities *modelcaps.Store) *Handler {
	h.modelCapabilities = capabilities
	return h
}

func (h *Handler) WithChannels(channelHandler http.Handler) *Handler {
	h.router.Mount("/{agent_id}/channels", channelHandler)
	return h
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.router.ServeHTTP(w, r)
}

func (h *Handler) notFound(http.ResponseWriter, *http.Request) error {
	return agentRouteNotFound()
}

func (h *Handler) create(w http.ResponseWriter, r *http.Request) error {
	principal, ok := auth.PrincipalFromContext(r.Context())
	if !ok {
		return agentAuthenticationRequired()
	}

	body, err := httpapi.DecodeObjectBodyAs[agentMutationRequest](w, r, maxAgentBodySize)
	if err != nil {
		return invalidRequest(err)
	}
	agentID, err := ids.New("agent_")
	if err != nil {
		return internalError("Could not generate agent ID", fmt.Errorf("generate agent ID: %w", err))
	}
	state, err := h.stateFromCreate(r, principal, agentID, body)
	if err != nil {
		return agentMutationError(err)
	}
	versionID, err := ids.New("agentver_")
	if err != nil {
		return internalError("Could not generate agent version ID", fmt.Errorf("generate agent version ID: %w", err))
	}
	now := time.Now().UTC()
	created, err := h.db.CreateAgent(r.Context(), db.Agent{
		UUID:                uuid.NewV4().String(),
		ExternalID:          agentID,
		WorkspaceUUID:       principal.WorkspaceUUID,
		CreatedByAPIKeyUUID: principal.APIKeyUUID,
		CurrentVersion:      1,
		Name:                state.Name,
		Description:         state.Description,
		System:              state.System,
		Model:               state.Model,
		MCPServers:          state.MCPServers,
		Metadata:            state.Metadata,
		Multiagent:          state.Multiagent,
		Skills:              state.Skills,
		Tools:               state.Tools,
		CreatedAt:           now,
		UpdatedAt:           now,
	}, versionID)
	if err != nil {
		return internalError("Could not create agent", fmt.Errorf("create agent %q: %w", agentID, err))
	}
	h.enqueueWebhook(r.Context(), principal, "agent.created", created.ExternalID, created.CreatedAt)
	httpapi.WriteJSON(w, http.StatusOK, responseFromAgent(created))
	return nil
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) error {
	principal, _ := auth.PrincipalFromContext(r.Context())
	limit, err := httpapi.ParseLimit(r, 100)
	if err != nil {
		return invalidRequest(err)
	}
	cursor, err := decodeAgentCursor(r.URL.Query().Get("page"))
	if err != nil {
		return invalidRequest(err)
	}
	createdAtGTE, err := httpapi.ParseOptionalTime(r, "created_at[gte]")
	if err != nil {
		return invalidRequest(err)
	}
	createdAtLTE, err := httpapi.ParseOptionalTime(r, "created_at[lte]")
	if err != nil {
		return invalidRequest(err)
	}
	includeArchived, err := parseOptionalBool(r, "include_archived")
	if err != nil {
		return invalidRequest(err)
	}

	records, hasMore, err := h.db.ListAgentsPage(r.Context(), db.ListAgentsPageParams{
		WorkspaceUUID:   principal.WorkspaceUUID,
		Limit:           limit,
		Cursor:          cursor,
		IncludeArchived: includeArchived,
		CreatedAtGTE:    createdAtGTE,
		CreatedAtLTE:    createdAtLTE,
	})
	if err != nil {
		return internalError("Could not list agents", fmt.Errorf("list agents: %w", err))
	}
	data := responsesFromAgents(records)
	var nextPage *string
	if hasMore && len(records) > 0 {
		value := encodeAgentCursor(records[len(records)-1])
		nextPage = &value
	}
	httpapi.WriteJSON(w, http.StatusOK, pageResponse{Data: data, NextPage: nextPage})
	return nil
}

func (h *Handler) Search(w http.ResponseWriter, r *http.Request) {
	h.errorAdapter.Wrap(h.search)(w, r)
}

func (h *Handler) search(w http.ResponseWriter, r *http.Request) error {
	principal, ok := auth.PrincipalFromContext(r.Context())
	if !ok {
		return agentAuthenticationRequired()
	}
	body, err := decodeSearchRequest(w, r)
	if err != nil {
		return invalidRequest(err)
	}
	cursor, err := decodeAgentCursor(derefString(body.Page))
	if err != nil {
		return invalidRequest(err)
	}

	records, hasMore, err := h.db.SearchAgentsPage(r.Context(), db.SearchAgentsPageParams{
		WorkspaceUUID:   principal.WorkspaceUUID,
		Name:            strings.TrimSpace(body.Name),
		Limit:           searchLimit(body.Limit),
		Cursor:          cursor,
		IncludeArchived: derefBool(body.IncludeArchived),
	})
	if err != nil {
		return internalError("Could not search agents", fmt.Errorf("search agents: %w", err))
	}
	data := responsesFromAgents(records)
	var nextPage *string
	if hasMore && len(records) > 0 {
		value := encodeAgentCursor(records[len(records)-1])
		nextPage = &value
	}
	httpapi.WriteJSON(w, http.StatusOK, pageResponse{Data: data, NextPage: nextPage})
	return nil
}

func (h *Handler) retrieveRoute(w http.ResponseWriter, r *http.Request) error {
	return h.retrieve(w, r, chi.URLParam(r, "agent_id"))
}

func (h *Handler) retrieve(w http.ResponseWriter, r *http.Request, agentID string) error {
	principal, _ := auth.PrincipalFromContext(r.Context())
	rawVersion := strings.TrimSpace(r.URL.Query().Get("version"))
	var record db.Agent
	var err error
	if rawVersion == "" {
		record, err = h.db.GetAgent(r.Context(), principal.WorkspaceUUID, agentID)
	} else {
		version, parseErr := strconv.Atoi(rawVersion)
		if parseErr != nil || version < 1 {
			return invalidRequest(errors.New("version must be at least 1"))
		}
		record, err = h.db.GetAgentVersion(r.Context(), principal.WorkspaceUUID, agentID, version)
	}
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return agentNotFound(agentID, err)
		}
		return internalError("Could not retrieve agent", fmt.Errorf("retrieve agent %q: %w", agentID, err))
	}
	httpapi.WriteJSON(w, http.StatusOK, responseFromAgent(record))
	return nil
}

func (h *Handler) updateRoute(w http.ResponseWriter, r *http.Request) error {
	return h.update(w, r, chi.URLParam(r, "agent_id"))
}

func (h *Handler) update(w http.ResponseWriter, r *http.Request, agentID string) error {
	principal, _ := auth.PrincipalFromContext(r.Context())

	body, err := httpapi.DecodeObjectBodyAs[agentMutationRequest](w, r, maxAgentBodySize)
	if err != nil {
		return invalidRequest(err)
	}
	expectedVersion := 0
	if len(body.Version) > 0 {
		expectedVersion, err = parseRequiredVersion(body.Version)
		if err != nil {
			return invalidRequest(err)
		}
	}
	for {
		current, err := h.db.GetAgent(r.Context(), principal.WorkspaceUUID, agentID)
		if err != nil {
			if errors.Is(err, db.ErrNotFound) {
				return agentNotFound(agentID, err)
			}
			return internalError("Could not update agent", fmt.Errorf("retrieve agent %q for update: %w", agentID, err))
		}
		nextState, err := h.stateFromUpdate(r, principal, current, body)
		if err != nil {
			return agentMutationError(err)
		}
		updateVersion := expectedVersion
		if updateVersion == 0 {
			updateVersion = current.CurrentVersion
		}
		versionID, err := ids.New("agentver_")
		if err != nil {
			return internalError("Could not generate agent version ID", fmt.Errorf("generate agent version ID: %w", err))
		}
		updated, err := h.db.UpdateAgent(r.Context(), principal.WorkspaceUUID, agentID, updateVersion, db.Agent{
			Name:        nextState.Name,
			Description: nextState.Description,
			System:      nextState.System,
			Model:       nextState.Model,
			MCPServers:  nextState.MCPServers,
			Metadata:    nextState.Metadata,
			Multiagent:  nextState.Multiagent,
			Skills:      nextState.Skills,
			Tools:       nextState.Tools,
			UpdatedAt:   time.Now().UTC(),
		}, versionID)
		if errors.Is(err, db.ErrVersionConflict) && expectedVersion == 0 {
			continue
		}
		if err != nil {
			if errors.Is(err, db.ErrInvalidState) {
				return archivedAgentCannotBeUpdated(err)
			}
			if errors.Is(err, db.ErrVersionConflict) {
				return agentVersionConflict(err)
			}
			if errors.Is(err, db.ErrNotFound) {
				return agentNotFound(agentID, err)
			}
			return internalError("Could not update agent", fmt.Errorf("update agent %q: %w", agentID, err))
		}
		if updated.CurrentVersion > current.CurrentVersion {
			h.enqueueWebhook(r.Context(), principal, "agent.updated", updated.ExternalID, updated.UpdatedAt)
		}
		httpapi.WriteJSON(w, http.StatusOK, responseFromAgent(updated))
		return nil
	}
}

func (h *Handler) archiveRoute(w http.ResponseWriter, r *http.Request) error {
	return h.archive(w, r, chi.URLParam(r, "agent_id"))
}

func (h *Handler) archive(w http.ResponseWriter, r *http.Request, agentID string) error {
	principal, _ := auth.PrincipalFromContext(r.Context())
	record, changed, err := h.deployments.ArchiveAgent(r.Context(), principal.WorkspaceUUID, agentID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return agentNotFound(agentID, err)
		}
		return internalError("Could not archive agent", fmt.Errorf("archive agent %q: %w", agentID, err))
	}
	if changed {
		h.enqueueWebhook(r.Context(), principal, "agent.archived", record.ExternalID, *record.ArchivedAt)
	}
	httpapi.WriteJSON(w, http.StatusOK, responseFromAgent(record))
	return nil
}

func (h *Handler) versionsRoute(w http.ResponseWriter, r *http.Request) error {
	return h.versions(w, r, chi.URLParam(r, "agent_id"))
}

func (h *Handler) versions(w http.ResponseWriter, r *http.Request, agentID string) error {
	principal, _ := auth.PrincipalFromContext(r.Context())

	limit, err := httpapi.ParseLimit(r, 100)
	if err != nil {
		return invalidRequest(err)
	}
	cursor, err := decodeVersionCursor(r.URL.Query().Get("page"))
	if err != nil {
		return invalidRequest(err)
	}
	records, hasMore, err := h.db.ListAgentVersionsPage(r.Context(), db.ListAgentVersionsPageParams{
		WorkspaceUUID:   principal.WorkspaceUUID,
		AgentExternalID: agentID,
		Limit:           limit,
		Cursor:          cursor,
	})
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return agentNotFound(agentID, err)
		}
		return internalError("Could not list agent versions", fmt.Errorf("list agent %q versions: %w", agentID, err))
	}
	data := responsesFromAgents(records)
	var nextPage *string
	if hasMore && len(records) > 0 {
		value := encodeVersionCursor(records[len(records)-1])
		nextPage = &value
	}
	httpapi.WriteJSON(w, http.StatusOK, pageResponse{Data: data, NextPage: nextPage})
	return nil
}

func (h *Handler) stateFromCreate(r *http.Request, principal auth.Principal, agentID string, body *agentMutationRequest) (agentState, error) {
	var state agentState
	name, err := parseAgentName(body.Name)
	if err != nil {
		return agentState{}, err
	}
	state.Name = name
	if len(body.Model) == 0 {
		return agentState{}, errors.New("model is required")
	}
	model, err := h.normalizeConfiguredModel(
		r.Context(), principal.OrganizationUUID, principal.WorkspaceUUID, body.Model,
	)
	if err != nil {
		return agentState{}, err
	}
	if state.Model, err = jsonx.Encode(model); err != nil {
		return agentState{}, err
	}
	if len(body.Description) > 0 {
		if state.Description, err = nullableStringFromRaw(body.Description, "description"); err != nil {
			return agentState{}, err
		}
	}
	if len(body.System) > 0 {
		if state.System, err = nullableStringFromRaw(body.System, "system"); err != nil {
			return agentState{}, err
		}
	}
	if state.MCPServers, err = normalizeMCPServers(rawOrDefault(body.MCPServers, `[]`)); err != nil {
		return agentState{}, err
	}
	if state.Metadata, err = httpapi.NormalizeMetadata(rawOrDefault(body.Metadata, `{}`), validateMetadata); err != nil {
		return agentState{}, err
	}
	if state.Skills, err = normalizeSkills(rawOrDefault(body.Skills, `[]`)); err != nil {
		return agentState{}, err
	}
	if state.Tools, err = normalizeTools(rawOrDefault(body.Tools, `[]`), state.MCPServers); err != nil {
		return agentState{}, err
	}
	if state.Multiagent, err = h.normalizeMultiagent(r, principal, agentID, 1, body.Multiagent); err != nil {
		return agentState{}, err
	}
	if err := h.validateCMARosterGeography(r, principal, state, agentID, 1); err != nil {
		return agentState{}, err
	}
	return state, nil
}

func (h *Handler) stateFromUpdate(r *http.Request, principal auth.Principal, current db.Agent, body *agentMutationRequest) (agentState, error) {
	modelRaw := append(json.RawMessage(nil), current.Model...)
	if len(body.Model) > 0 {
		model, err := h.normalizeConfiguredModel(
			r.Context(), principal.OrganizationUUID, principal.WorkspaceUUID, body.Model,
		)
		if err != nil {
			return agentState{}, err
		}
		modelRaw, err = jsonx.Encode(model)
		if err != nil {
			return agentState{}, err
		}
	}
	state := agentState{
		Name:        current.Name,
		Description: current.Description,
		System:      current.System,
		Model:       modelRaw,
		MCPServers:  current.MCPServers,
		Metadata:    current.Metadata,
		Multiagent:  current.Multiagent,
		Skills:      current.Skills,
		Tools:       current.Tools,
	}
	if len(body.Name) > 0 {
		name, err := parseAgentName(body.Name)
		if err != nil {
			return agentState{}, err
		}
		state.Name = name
	}
	if len(body.Description) > 0 {
		description, err := nullableStringFromRaw(body.Description, "description")
		if err != nil {
			return agentState{}, err
		}
		state.Description = description
	}
	if len(body.System) > 0 {
		system, err := nullableStringFromRaw(body.System, "system")
		if err != nil {
			return agentState{}, err
		}
		state.System = system
	}
	if len(body.MCPServers) > 0 {
		mcpServers, err := normalizeMCPServers(clearableArray(body.MCPServers))
		if err != nil {
			return agentState{}, err
		}
		state.MCPServers = mcpServers
	}
	if len(body.Skills) > 0 {
		skills, err := normalizeSkills(clearableArray(body.Skills))
		if err != nil {
			return agentState{}, err
		}
		state.Skills = skills
	}
	if len(body.Tools) > 0 {
		tools, err := normalizeTools(clearableArray(body.Tools), state.MCPServers)
		if err != nil {
			return agentState{}, err
		}
		state.Tools = tools
	} else if len(body.MCPServers) > 0 {
		if err := validateMCPToolReferences(state.Tools, state.MCPServers); err != nil {
			return agentState{}, err
		}
	}
	if len(body.Metadata) > 0 {
		metadata, err := httpapi.PatchMetadata(state.Metadata, body.Metadata, validateMetadata)
		if err != nil {
			return agentState{}, err
		}
		state.Metadata = metadata
	}
	if len(body.Multiagent) > 0 {
		merged, err := mergeCMAMultiagent(current.Multiagent, body.Multiagent)
		if err != nil {
			return agentState{}, err
		}
		multiagent, err := h.normalizeMultiagent(r, principal, current.ExternalID, current.CurrentVersion+1, merged)
		if err != nil {
			return agentState{}, err
		}
		state.Multiagent = multiagent
	}
	if err := h.validateCMARosterGeography(r, principal, state, current.ExternalID, current.CurrentVersion+1); err != nil {
		return agentState{}, err
	}
	return state, nil
}

func (h *Handler) normalizeMultiagent(r *http.Request, principal auth.Principal, selfID string, selfVersion int, raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 || httpapi.IsJSONNull(raw) {
		return nil, nil
	}
	var body struct {
		Type   string            `json:"type"`
		Agents []json.RawMessage `json:"agents"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, errors.New("multiagent must be an object")
	}
	if body.Type == "multiagent_20261001" {
		return h.normalizeCMAMultiagent(r, principal, selfID, selfVersion, raw)
	}
	if body.Type != "coordinator" {
		return nil, errors.New("multiagent.type must be coordinator or multiagent_20261001")
	}
	if len(body.Agents) < 1 || len(body.Agents) > 20 {
		return nil, errors.New("multiagent.agents must contain between 1 and 20 entries")
	}
	resolved := make([]agentReference, 0, len(body.Agents))
	seen := make(map[string]struct{}, len(body.Agents))
	selfCount := 0
	for _, item := range body.Agents {
		ref, isSelf, err := h.resolveRosterEntry(r, principal, selfID, selfVersion, item)
		if err != nil {
			return nil, err
		}
		if isSelf {
			selfCount++
			if selfCount > 1 {
				return nil, errors.New("multiagent.agents may contain at most one self entry")
			}
		}
		key := ref.ID
		if _, ok := seen[key]; ok {
			return nil, errors.New("multiagent.agents must reference distinct agents")
		}
		seen[key] = struct{}{}
		resolved = append(resolved, ref)
	}
	return jsonx.Encode(map[string]any{"agents": resolved, "type": "coordinator"})
}

func (h *Handler) resolveRosterEntry(r *http.Request, principal auth.Principal, selfID string, selfVersion int, raw json.RawMessage) (agentReference, bool, error) {
	var id string
	var version int
	var rawString string
	if json.Unmarshal(raw, &rawString) == nil {
		id = rawString
	} else {
		var object struct {
			ID      string `json:"id"`
			Type    string `json:"type"`
			Version *int   `json:"version"`
		}
		if err := json.Unmarshal(raw, &object); err != nil {
			return agentReference{}, false, errors.New("multiagent agent entry must be a string or object")
		}
		switch object.Type {
		case "self":
			return agentReference{ID: selfID, Type: "agent", Version: selfVersion}, true, nil
		case "agent":
			id = object.ID
			if object.Version != nil {
				version = *object.Version
				if version < 1 {
					return agentReference{}, false, errors.New("multiagent agent version must be at least 1")
				}
			}
		default:
			return agentReference{}, false, errors.New("multiagent agent entry type must be agent or self")
		}
	}
	if strings.TrimSpace(id) == "" {
		return agentReference{}, false, errors.New("multiagent agent id must be non-empty")
	}
	if id == selfID && version == 0 {
		return agentReference{ID: selfID, Type: "agent", Version: selfVersion}, false, nil
	}
	if version > 0 {
		record, err := h.db.GetAgentVersion(r.Context(), principal.WorkspaceUUID, id, version)
		if err != nil {
			return agentReference{}, false, errors.New("multiagent referenced agent version not found")
		}
		return resolvedRosterReference(record, selfID)
	}
	record, err := h.db.GetAgent(r.Context(), principal.WorkspaceUUID, id)
	if err != nil {
		return agentReference{}, false, errors.New("multiagent referenced agent not found")
	}
	if record.ArchivedAt != nil {
		return agentReference{}, false, errors.New("multiagent referenced agent must not be archived")
	}
	return resolvedRosterReference(record, selfID)
}

func resolvedRosterReference(record db.Agent, selfID string) (agentReference, bool, error) {
	if record.ExternalID != selfID && len(record.Multiagent) > 0 && !httpapi.IsJSONNull(record.Multiagent) {
		return agentReference{}, false, errNestedMultiagentReference
	}
	return agentReference{ID: record.ExternalID, Type: "agent", Version: record.CurrentVersion}, false, nil
}

func decodeSearchRequest(w http.ResponseWriter, r *http.Request) (*searchRequest, error) {
	body, err := httpapi.DecodeObjectBodyAs[searchRequest](w, r, maxAgentBodySize)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(body.Name) == "" {
		return nil, errors.New("name is required")
	}
	if body.Limit != nil && (*body.Limit < 0 || *body.Limit > 100) {
		return nil, errors.New("limit must be between 1 and 100")
	}
	return body, nil
}

func searchLimit(limit *int) int {
	if limit == nil || *limit == 0 {
		return 20
	}
	return *limit
}

func derefBool(value *bool) bool {
	return value != nil && *value
}

func derefString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func parseAgentName(raw json.RawMessage) (string, error) {
	value, err := parseRequiredRawString(raw, "name")
	if err != nil {
		return "", err
	}
	if utf8.RuneCountInString(value) > 256 {
		return "", errInvalidAgentNameLength
	}
	return value, nil
}

func parseRequiredRawString(raw json.RawMessage, name string) (string, error) {
	if len(raw) == 0 {
		return "", fmt.Errorf("%s is required", name)
	}
	if httpapi.IsJSONNull(raw) {
		return "", fmt.Errorf("%s cannot be null", name)
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", fmt.Errorf("%s must be a string", name)
	}
	if strings.TrimSpace(value) == "" {
		return "", fmt.Errorf("%s must be non-empty", name)
	}
	return value, nil
}

func nullableStringFromRaw(raw json.RawMessage, name string) (*string, error) {
	if httpapi.IsJSONNull(raw) {
		return nil, nil
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, fmt.Errorf("%s must be a string or null", name)
	}
	return &value, nil
}

func parseRequiredVersion(raw json.RawMessage) (int, error) {
	var version int
	if err := json.Unmarshal(raw, &version); err != nil || version < 1 {
		return 0, errors.New("version must be at least 1")
	}
	return version, nil
}

type agentModelInput struct {
	ID           *string         `json:"id"`
	Speed        *string         `json:"speed"`
	InferenceGeo *string         `json:"inference_geo"`
	Effort       json.RawMessage `json:"effort"`
}

type normalizedAgentModel struct {
	ID           string       `json:"id"`
	Speed        string       `json:"speed"`
	InferenceGeo string       `json:"inference_geo,omitempty"`
	Effort       *modelEffort `json:"effort,omitempty"`
}

func normalizeModel(raw json.RawMessage) (normalizedAgentModel, error) {
	if httpapi.IsJSONNull(raw) {
		return normalizedAgentModel{}, errors.New("model cannot be null")
	}
	var modelID string
	if json.Unmarshal(raw, &modelID) == nil {
		if modelID == "" {
			return normalizedAgentModel{}, errors.New("model id must be non-empty")
		}
		return normalizedAgentModel{
			ID:    modelID,
			Speed: "standard",
		}, nil
	}
	var model agentModelInput
	if err := json.Unmarshal(raw, &model); err != nil {
		return normalizedAgentModel{}, errors.New("model must be a string or object")
	}
	if model.ID == nil {
		return normalizedAgentModel{}, errors.New("model.id is required")
	}
	modelID = *model.ID
	if modelID == "" {
		return normalizedAgentModel{}, errors.New("model.id must be a non-empty string")
	}
	normalized := normalizedAgentModel{
		ID:    modelID,
		Speed: "standard",
	}
	if model.Speed != nil {
		if *model.Speed != "standard" && *model.Speed != "fast" {
			return normalizedAgentModel{}, errors.New("model.speed must be standard or fast")
		}
		normalized.Speed = *model.Speed
	}
	if model.InferenceGeo != nil {
		if *model.InferenceGeo != "us" && *model.InferenceGeo != "global" {
			return normalizedAgentModel{}, errInvalidInferenceGeo
		}
		normalized.InferenceGeo = *model.InferenceGeo
	}
	var err error
	normalized.Effort, err = normalizeModelEffort(model.Effort)
	if err != nil {
		return normalizedAgentModel{}, err
	}
	return normalized, nil
}

func (h *Handler) normalizeConfiguredModel(
	ctx context.Context,
	organizationUUID, workspaceUUID string,
	raw json.RawMessage,
) (normalizedAgentModel, error) {
	model, err := normalizeModel(raw)
	if err != nil {
		return normalizedAgentModel{}, err
	}
	selected, err := llmproviders.LookupConfiguredModel(ctx, h.db, organizationUUID, model.ID)
	if errors.Is(err, llmproviders.ErrModelNotConfigured) {
		return normalizedAgentModel{}, fmt.Errorf("model %q is not configured for this workspace", model.ID)
	}
	if errors.Is(err, llmproviders.ErrAmbiguousModel) {
		return normalizedAgentModel{}, err
	}
	if err != nil {
		return normalizedAgentModel{}, configuredModelError(err)
	}
	model.ID = selected.QualifiedModelID()
	if model.Effort == nil {
		return model, nil
	}
	if err := RejectUnsupportedModelEffort(h.modelCapabilities, selected.UpstreamModelID, selected.Provider.APIBackend, model.Effort.Type); err != nil {
		return normalizedAgentModel{}, err
	}
	return model, nil
}

func normalizeMCPServers(raw json.RawMessage) (json.RawMessage, error) {
	if httpapi.IsJSONNull(raw) {
		return json.RawMessage(`[]`), nil
	}
	var servers []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &servers); err != nil {
		return nil, errors.New("mcp_servers must be an array")
	}
	if len(servers) > 20 {
		return nil, errors.New("mcp_servers must contain at most 20 servers")
	}
	seen := map[string]struct{}{}
	normalized := make([]map[string]string, 0, len(servers))
	for _, server := range servers {
		name, err := requiredRawString(server["name"], "mcp_servers.name")
		if err != nil {
			return nil, err
		}
		if !mcpnames.Valid(name) {
			return nil, errInvalidMCPServerName
		}
		if _, ok := seen[name]; ok {
			return nil, errors.New("mcp_servers.name must be unique")
		}
		seen[name] = struct{}{}
		serverType, err := requiredRawString(server["type"], "mcp_servers.type")
		if err != nil {
			return nil, err
		}
		if serverType != "url" {
			return nil, errors.New("mcp_servers.type must be url")
		}
		url, err := requiredRawString(server["url"], "mcp_servers.url")
		if err != nil {
			return nil, err
		}
		if len(url) > 2048 {
			return nil, errors.New("mcp_servers.url must be at most 2048 characters")
		}
		if !validMCPServerURL(url) {
			return nil, errors.New("mcp_servers.url must be an HTTP or HTTPS absolute URL without credentials or fragment")
		}
		normalized = append(normalized, map[string]string{"name": name, "type": "url", "url": url})
	}
	return jsonx.Encode(normalized)
}

func validMCPServerURL(value string) bool {
	parsed, err := url.Parse(value)
	return err == nil &&
		(parsed.Scheme == "http" || parsed.Scheme == "https") &&
		parsed.IsAbs() && parsed.Hostname() != "" && parsed.User == nil && parsed.Fragment == ""
}

func validateMetadata(metadata map[string]string) error {
	if len(metadata) > 16 {
		return errors.New("metadata must contain at most 16 keys")
	}
	for key, value := range metadata {
		if key == "" || len(key) > 64 {
			return errors.New("metadata keys must be between 1 and 64 characters")
		}
		if key == quickstartEnvironmentPackagesMetadataKey {
			if len(value) > maxQuickstartPackageMetadataBytes {
				return errors.New("quickstart_environment_packages metadata must be at most 1048576 bytes")
			}
			continue
		}
		if len(value) > 512 {
			return errors.New("metadata values must be at most 512 characters")
		}
	}
	return nil
}

func normalizeSkills(raw json.RawMessage) (json.RawMessage, error) {
	if httpapi.IsJSONNull(raw) {
		return json.RawMessage(`[]`), nil
	}
	var skills []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &skills); err != nil {
		return nil, errors.New("skills must be an array")
	}
	if len(skills) > skillsapi.MaxSessionSkills {
		return nil, fmt.Errorf("skills must contain at most %d skills", skillsapi.MaxSessionSkills)
	}
	normalized := make([]map[string]string, 0, len(skills))
	for _, skill := range skills {
		skillType, err := requiredRawString(skill["type"], "skills.type")
		if err != nil {
			return nil, err
		}
		if skillType != "anthropic" && skillType != "custom" {
			return nil, errors.New("skills.type must be anthropic or custom")
		}
		skillID, err := requiredRawString(skill["skill_id"], "skills.skill_id")
		if err != nil {
			return nil, err
		}
		version := "latest"
		if rawVersion, ok := skill["version"]; ok && !httpapi.IsJSONNull(rawVersion) {
			if err := json.Unmarshal(rawVersion, &version); err != nil || version == "" {
				return nil, errors.New("skills.version must be a non-empty string")
			}
		}
		normalized = append(normalized, map[string]string{"skill_id": skillID, "type": skillType, "version": version})
	}
	return jsonx.Encode(normalized)
}

func normalizeTools(raw json.RawMessage, mcpServers json.RawMessage) (json.RawMessage, error) {
	if httpapi.IsJSONNull(raw) {
		raw = json.RawMessage(`[]`)
	}
	var tools []map[string]any
	if err := json.Unmarshal(raw, &tools); err != nil {
		return nil, errors.New("tools must be an array")
	}
	total := 0
	serverNames, err := mcpServerNames(mcpServers)
	if err != nil {
		return nil, err
	}
	referencedMCPServers := map[string]struct{}{}
	seenToolsets := map[string]struct{}{}
	seenCustomTools := map[string]struct{}{}
	normalized := make([]map[string]any, 0, len(tools))
	for _, tool := range tools {
		total++
		toolType, _ := tool["type"].(string)
		switch toolType {
		case "agent_toolset_20260401":
			if _, exists := seenToolsets[toolType]; exists {
				return nil, errors.New("agent toolset must be unique")
			}
			seenToolsets[toolType] = struct{}{}
			defaultConfig, err := normalizeDefaultConfig(tool["default_config"], "always_allow")
			if err != nil {
				return nil, err
			}
			configs, err := normalizeAgentToolConfigs(tool["configs"], permissionPolicyType(defaultConfig, "always_allow"))
			if err != nil {
				return nil, err
			}
			total += len(configs)
			normalized = append(normalized, map[string]any{"configs": configs, "default_config": defaultConfig, "type": toolType})
		case "mcp_toolset":
			name, _ := tool["mcp_server_name"].(string)
			if name == "" {
				return nil, errors.New("mcp_toolset.mcp_server_name is required")
			}
			if !mcpnames.Valid(name) {
				return nil, errInvalidMCPToolsetServerName
			}
			if _, ok := serverNames[name]; !ok {
				return nil, errors.New("mcp_toolset.mcp_server_name must reference an MCP server")
			}
			toolsetKey := toolType + ":" + name
			if _, exists := seenToolsets[toolsetKey]; exists {
				return nil, errors.New("mcp toolset server names must be unique")
			}
			seenToolsets[toolsetKey] = struct{}{}
			referencedMCPServers[name] = struct{}{}
			defaultConfig, err := normalizeDefaultConfig(tool["default_config"], "always_ask")
			if err != nil {
				return nil, err
			}
			configs, err := normalizeMCPToolConfigs(tool["configs"], permissionPolicyType(defaultConfig, "always_ask"))
			if err != nil {
				return nil, err
			}
			total += len(configs)
			normalized = append(normalized, map[string]any{"configs": configs, "default_config": defaultConfig, "mcp_server_name": name, "type": toolType})
		case "custom":
			custom, err := normalizeCustomTool(tool)
			if err != nil {
				return nil, err
			}
			customKey := strings.ToLower(custom["name"].(string))
			if _, exists := seenCustomTools[customKey]; exists {
				return nil, errors.New("custom tool names must be unique")
			}
			seenCustomTools[customKey] = struct{}{}
			normalized = append(normalized, custom)
		default:
			return nil, errors.New("tools.type must be agent_toolset_20260401, mcp_toolset, or custom")
		}
	}
	if len(referencedMCPServers) != len(serverNames) {
		return nil, errors.New("every mcp_servers entry must be referenced by an mcp_toolset")
	}
	if total > 128 {
		return nil, errors.New("tools must contain at most 128 total tools")
	}
	return jsonx.Encode(normalized)
}

func validateMCPToolReferences(tools json.RawMessage, mcpServers json.RawMessage) error {
	_, err := normalizeTools(tools, mcpServers)
	return err
}

func normalizeAgentToolConfigs(value any, defaultPolicy string) ([]map[string]any, error) {
	var configs []map[string]any
	if value != nil {
		raw, err := json.Marshal(value)
		if err != nil {
			return nil, errors.New("tools.configs must be an array")
		}
		if err := json.Unmarshal(raw, &configs); err != nil {
			return nil, errors.New("tools.configs must be an array")
		}
	}
	allowed := map[string]struct{}{
		"ask_user_question": {}, "bash": {}, "edit": {}, "glob": {}, "grep": {},
		"read": {}, "web_fetch": {}, "web_search": {}, "write": {}, sessionports.ToolName: {},
	}
	normalized := make([]map[string]any, 0, len(configs))
	seen := map[string]struct{}{}
	for _, config := range configs {
		name, _ := config["name"].(string)
		if _, ok := allowed[name]; !ok {
			return nil, errors.New("agent tool config name is invalid")
		}
		if _, exists := seen[name]; exists {
			return nil, errors.New("agent tool config names must be unique")
		}
		seen[name] = struct{}{}
		enabled, err := boolWithDefault(config["enabled"], true, "tools.configs.enabled")
		if err != nil {
			return nil, err
		}
		policy, err := normalizePermissionPolicy(config["permission_policy"], defaultPolicy)
		if err != nil {
			return nil, err
		}
		entry := map[string]any{"enabled": enabled, "name": name, "type": name, "permission_policy": policy}
		if name == "web_search" || name == "web_fetch" {
			raw, err := json.Marshal(config)
			if err != nil {
				return nil, err
			}
			if _, err := webtools.ParseToolConfig(raw); err != nil {
				return nil, err
			}
			for _, field := range []string{"allowed_domains", "blocked_domains", "max_content_tokens", "user_location"} {
				if value, ok := config[field]; ok {
					entry[field] = value
				}
			}
		}
		normalized = append(normalized, entry)
	}
	if _, configured := seen["ask_user_question"]; !configured {
		normalized = append(normalized, map[string]any{
			"enabled":           false,
			"name":              "ask_user_question",
			"type":              "ask_user_question",
			"permission_policy": map[string]string{"type": "always_allow"},
		})
	}
	return normalized, nil
}

func normalizeMCPToolConfigs(value any, defaultPolicy string) ([]map[string]any, error) {
	if value == nil {
		return []map[string]any{}, nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, errors.New("tools.configs must be an array")
	}
	var configs []map[string]any
	if err := json.Unmarshal(raw, &configs); err != nil {
		return nil, errors.New("tools.configs must be an array")
	}
	normalized := make([]map[string]any, 0, len(configs))
	seen := map[string]struct{}{}
	for _, config := range configs {
		name, _ := config["name"].(string)
		if !mcpToolNamePattern.MatchString(name) || len(name) > 128 {
			return nil, errors.New("mcp tool config name must match ^[A-Za-z0-9_.-]{1,128}$")
		}
		if _, exists := seen[name]; exists {
			return nil, errors.New("mcp tool config names must be unique")
		}
		seen[name] = struct{}{}
		enabled, err := boolWithDefault(config["enabled"], true, "tools.configs.enabled")
		if err != nil {
			return nil, err
		}
		policy, err := normalizePermissionPolicy(config["permission_policy"], defaultPolicy)
		if err != nil {
			return nil, err
		}
		normalized = append(normalized, map[string]any{"enabled": enabled, "name": name, "permission_policy": policy})
	}
	return normalized, nil
}

func normalizeDefaultConfig(value any, defaultPolicy string) (map[string]any, error) {
	if value == nil {
		return map[string]any{"enabled": true, "permission_policy": map[string]string{"type": defaultPolicy}}, nil
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("default_config must be an object")
	}
	enabled, err := boolWithDefault(object["enabled"], true, "default_config.enabled")
	if err != nil {
		return nil, err
	}
	policy, err := normalizePermissionPolicy(object["permission_policy"], defaultPolicy)
	if err != nil {
		return nil, err
	}
	return map[string]any{"enabled": enabled, "permission_policy": policy}, nil
}

func normalizePermissionPolicy(value any, defaultPolicy string) (map[string]string, error) {
	if value == nil {
		return map[string]string{"type": defaultPolicy}, nil
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("permission_policy must be an object")
	}
	policyType, _ := object["type"].(string)
	if policyType != "always_allow" && policyType != "always_ask" && policyType != "auto" {
		return nil, errors.New("permission_policy.type must be always_allow, always_ask, or auto")
	}
	return map[string]string{"type": policyType}, nil
}

func permissionPolicyType(config map[string]any, fallback string) string {
	policy, _ := config["permission_policy"].(map[string]string)
	if policy == nil {
		return fallback
	}
	if policy["type"] == "" {
		return fallback
	}
	return policy["type"]
}

func ValidateCustomToolName(name string) error {
	lower := strings.ToLower(name)
	if strings.HasPrefix(lower, "mcp__") {
		return errors.New("custom tool name must not start with mcp__ (reserved for MCP tools)")
	}
	if strings.HasPrefix(lower, "ant__") {
		return errors.New("custom tool name must not start with ant__ (reserved prefix)")
	}
	if !customToolNamePattern.MatchString(name) {
		return errors.New("custom tool name must match ^[A-Za-z0-9_-]{1,128}$")
	}
	if _, reserved := reservedCustomToolNames[lower]; reserved {
		return fmt.Errorf("custom tool name %q is reserved", name)
	}
	return nil
}

func ValidateCustomToolMetadata(name, description string) error {
	if err := ValidateCustomToolName(name); err != nil {
		return err
	}
	if n := utf8.RuneCountInString(description); n < 1 || n > 1024 {
		return errors.New("custom tool description must be between 1 and 1024 characters")
	}
	return nil
}

func ValidateSnapshotCustomTools(snapshot json.RawMessage) error {
	if len(snapshot) == 0 || httpapi.IsJSONNull(snapshot) {
		return nil
	}
	var parsed struct {
		Tools json.RawMessage `json:"tools"`
	}
	if err := json.Unmarshal(snapshot, &parsed); err != nil {
		return errors.New("agent snapshot is invalid")
	}
	if len(parsed.Tools) == 0 || httpapi.IsJSONNull(parsed.Tools) {
		return nil
	}
	var tools []map[string]any
	if err := json.Unmarshal(parsed.Tools, &tools); err != nil {
		return errors.New("agent snapshot tools must be an array")
	}
	seen := make(map[string]struct{})
	for _, tool := range tools {
		if tool == nil {
			return errors.New("agent snapshot tool must be an object")
		}
		if toolType, _ := tool["type"].(string); toolType != "custom" {
			continue
		}
		custom, err := normalizeCustomTool(tool)
		if err != nil {
			return err
		}
		key := strings.ToLower(custom["name"].(string))
		if _, exists := seen[key]; exists {
			return errors.New("custom tool names must be unique")
		}
		seen[key] = struct{}{}
	}
	return nil
}

var supportedCustomToolSchemaDialects = map[string]struct{}{
	"https://json-schema.org/draft/2020-12/schema":  {},
	"https://json-schema.org/draft/2020-12/schema#": {},
	"http://json-schema.org/draft/2020-12/schema":   {},
	"http://json-schema.org/draft/2020-12/schema#":  {},
	"http://json-schema.org/draft-07/schema":        {},
	"http://json-schema.org/draft-07/schema#":       {},
	"https://json-schema.org/draft-07/schema":       {},
	"https://json-schema.org/draft-07/schema#":      {},
}

func ValidateCustomToolInputSchema(schema map[string]any) error {
	if schema == nil {
		return errors.New("custom tool input_schema must be an object")
	}
	schemaType, _ := schema["type"].(string)
	if schemaType != "object" {
		return errors.New("custom tool input_schema.type must be object")
	}
	for key := range schema {
		if key != "properties" && strings.EqualFold(key, "properties") {
			return errors.New("custom tool input_schema.properties must be lowercase")
		}
	}
	if rawDialect, hasDialect := schema["$schema"]; hasDialect {
		dialect, ok := rawDialect.(string)
		if !ok {
			return errors.New("custom tool input_schema.$schema must be a string")
		}
		if _, supported := supportedCustomToolSchemaDialects[dialect]; !supported {
			return fmt.Errorf("unsupported custom tool input_schema.$schema dialect %q", dialect)
		}
	}
	raw, err := json.Marshal(schema)
	if err != nil {
		return errors.New("custom tool input_schema must be valid JSON Schema")
	}
	var parsed jsonschema.Schema
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return fmt.Errorf("custom tool input_schema is invalid: %w", err)
	}
	if _, err := parsed.Resolve(nil); err != nil {
		return fmt.Errorf("custom tool input_schema is invalid: %w", err)
	}
	return nil
}

func normalizeCustomTool(tool map[string]any) (map[string]any, error) {
	name, _ := tool["name"].(string)
	description, _ := tool["description"].(string)
	if err := ValidateCustomToolMetadata(name, description); err != nil {
		return nil, err
	}
	schema, ok := tool["input_schema"].(map[string]any)
	if !ok {
		return nil, errors.New("custom tool input_schema must be an object")
	}
	if err := ValidateCustomToolInputSchema(schema); err != nil {
		return nil, err
	}
	return map[string]any{"description": description, "input_schema": schema, "name": name, "type": "custom"}, nil
}

func mcpServerNames(raw json.RawMessage) (map[string]struct{}, error) {
	var servers []struct {
		Name string `json:"name"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &servers); err != nil {
			return nil, errors.New("stored mcp_servers are invalid")
		}
	}
	names := make(map[string]struct{}, len(servers))
	for _, server := range servers {
		names[server.Name] = struct{}{}
	}
	return names, nil
}

func rawOrDefault(raw json.RawMessage, fallback string) json.RawMessage {
	if len(raw) > 0 {
		return raw
	}
	return json.RawMessage(fallback)
}

func clearableArray(raw json.RawMessage) json.RawMessage {
	if httpapi.IsJSONNull(raw) {
		return json.RawMessage(`[]`)
	}
	return raw
}

func requiredRawString(raw json.RawMessage, name string) (string, error) {
	if len(raw) == 0 || httpapi.IsJSONNull(raw) {
		return "", fmt.Errorf("%s is required", name)
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil || value == "" {
		return "", fmt.Errorf("%s must be a non-empty string", name)
	}
	return value, nil
}

func boolWithDefault(value any, fallback bool, name string) (bool, error) {
	if value == nil {
		return fallback, nil
	}
	if parsed, ok := value.(bool); ok {
		return parsed, nil
	}
	return false, fmt.Errorf("%s must be a boolean", name)
}

func parseOptionalBool(r *http.Request, name string) (bool, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(name))
	if raw == "" {
		return false, nil
	}
	value, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("%s must be true or false", name)
	}
	return value, nil
}

func encodeAgentCursor(agent db.Agent) string {
	data, _ := json.Marshal(map[string]any{
		"created_at": agent.CreatedAt.UTC().Format(time.RFC3339Nano),
		"id":         agent.UUID,
	})
	return base64.RawURLEncoding.EncodeToString(data)
}

func decodeAgentCursor(raw string) (*db.AgentPageCursor, error) {
	if raw == "" {
		return nil, nil
	}
	data, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return nil, errors.New("page is invalid")
	}
	var cursor struct {
		CreatedAt string `json:"created_at"`
		ID        string `json:"id"`
	}
	if err := json.Unmarshal(data, &cursor); err != nil || cursor.ID == "" || cursor.CreatedAt == "" {
		return nil, errors.New("page is invalid")
	}
	createdAt, err := time.Parse(time.RFC3339Nano, cursor.CreatedAt)
	if err != nil {
		return nil, errors.New("page is invalid")
	}
	return &db.AgentPageCursor{CreatedAt: createdAt.UTC(), UUID: cursor.ID}, nil
}

func encodeVersionCursor(agent db.Agent) string {
	data, _ := json.Marshal(map[string]any{
		"id":      agent.UUID,
		"version": agent.CurrentVersion,
	})
	return base64.RawURLEncoding.EncodeToString(data)
}

func decodeVersionCursor(raw string) (*db.AgentVersionPageCursor, error) {
	if raw == "" {
		return nil, nil
	}
	data, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return nil, errors.New("page is invalid")
	}
	var cursor struct {
		ID      string `json:"id"`
		Version int    `json:"version"`
	}
	if err := json.Unmarshal(data, &cursor); err != nil || cursor.ID == "" || cursor.Version < 1 {
		return nil, errors.New("page is invalid")
	}
	return &db.AgentVersionPageCursor{Version: cursor.Version, UUID: cursor.ID}, nil
}

func responsesFromAgents(records []db.Agent) []agentResponse {
	data := make([]agentResponse, 0, len(records))
	for _, record := range records {
		data = append(data, responseFromAgent(record))
	}
	return data
}

func responseFromAgent(agent db.Agent) agentResponse {
	return agentResponse{
		ID:          agent.ExternalID,
		ArchivedAt:  httpapi.OptionalTime(agent.ArchivedAt),
		CreatedAt:   httpapi.FormatTime(agent.CreatedAt),
		Description: agent.Description,
		MCPServers:  httpapi.RawOr(agent.MCPServers, `[]`),
		Metadata:    httpapi.RawOr(agent.Metadata, `{}`),
		Model:       httpapi.RawOr(agent.Model, `{}`),
		Multiagent:  httpapi.RawOr(agent.Multiagent, `null`),
		Name:        agent.Name,
		Skills:      httpapi.RawOr(agent.Skills, `[]`),
		System:      agent.System,
		Tools:       httpapi.RawOr(agent.Tools, `[]`),
		Type:        "agent",
		UpdatedAt:   httpapi.FormatTime(agent.UpdatedAt),
		Version:     agent.CurrentVersion,
	}
}
