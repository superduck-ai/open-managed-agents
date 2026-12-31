package platformapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"uuid"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
	"github.com/superduck-ai/open-managed-agents/internal/workspaceaccess"

	"github.com/go-chi/chi/v5"
)

const defaultConsoleWorkspaceID = "default"

type consoleAPIKeyStore interface {
	ListConsoleAPIKeys(ctx context.Context, orgUUID string, workspaceUUID *string) ([]ConsoleAPIKey, error)
	CreateConsoleAPIKey(ctx context.Context, input CreateConsoleAPIKeyInput) (CreateConsoleAPIKeyResult, error)
	UpdateConsoleAPIKeyStatus(ctx context.Context, input UpdateConsoleAPIKeyStatusInput) (ConsoleAPIKey, error)
	CountConsoleAPIKeys(ctx context.Context, orgUUID string, workspaceUUID string) (int, error)
}

type consoleWorkspaceLister interface {
	ListConsoleWorkspaces(ctx context.Context, orgUUID string, includeArchived bool) ([]ConsoleWorkspace, error)
}

type consoleWorkspaceUpdater interface {
	UpdateConsoleWorkspace(ctx context.Context, orgUUID, workspaceID, name, displayColor string) (ConsoleWorkspace, error)
}

type consoleWorkspaceArchiver interface {
	ArchiveConsoleWorkspace(ctx context.Context, orgUUID, workspaceID string) (ConsoleWorkspace, error)
}

type consoleAPIKeyOrganizationCounter interface {
	CountConsoleAPIKeysByOrganization(ctx context.Context, orgUUID string) (map[string]int, error)
}

type consoleWorkspaceCreator interface {
	CreateConsoleWorkspace(ctx context.Context, input CreateConsoleWorkspaceInput) (ConsoleWorkspace, error)
}

type createConsoleWorkspaceRequest struct {
	Name          string `json:"name"`
	DisplayColor  string `json:"display_color"`
	Color         string `json:"color"`
	DataResidency any    `json:"data_residency"`
}

type createConsoleAPIKeyRequest struct {
	Name      string  `json:"name"`
	ExpiresAt *string `json:"expires_at"`
}

type updateConsoleAPIKeyRequest struct {
	Status string `json:"status"`
}

func RegisterConsoleOrganizationAPIKeyRoutes(r chi.Router, store OrganizationStore, logger *slog.Logger) {
	registerConsoleOrganizationAPIKeyRoutes(r, store, logger)
}

func registerConsoleOrganizationAPIKeyRoutes(r chi.Router, store OrganizationStore, logger *slog.Logger) {
	logger = logging.LoggerOrDefault(logger)
	r.Get("/api_keys", handleListConsoleAPIKeys(store, logger))
	r.Post("/workspaces", handleCreateConsoleWorkspace(store))
	r.Patch("/workspaces/{workspaceId}", handleUpdateConsoleWorkspace(store))
	r.Post("/workspaces/{workspaceId}/archive", handleArchiveConsoleWorkspace(store))
	r.Get("/workspaces/{workspaceId}/api_keys", handleListConsoleWorkspaceAPIKeys(store, logger))
	r.Post("/workspaces/{workspaceId}/api_keys", handleCreateConsoleWorkspaceAPIKey(store, logger))
	r.Post("/workspaces/{workspaceId}/api_keys/{apiKeyId}", handleUpdateConsoleWorkspaceAPIKey(store, logger))
	r.Get("/workspaces/{workspaceId}/api_keys/policy", handleGetConsoleWorkspaceAPIKeyPolicy)
	r.Get("/workspaces/{workspaceId}/api_key_count", handleCountConsoleWorkspaceAPIKeys(store, logger))
}

func logConsoleAPIKeyFailure(r *http.Request, logger *slog.Logger, message string, err error, orgUUID, workspaceUUID string) {
	attrs := []any{"error", err, "organization_id", orgUUID}
	if workspaceUUID != "" {
		attrs = append(attrs, "workspace_id", workspaceUUID)
	}
	logger.ErrorContext(r.Context(), message, attrs...)
}

func handleListConsoleWorkspaces(store OrganizationStore) http.HandlerFunc {
	workspaceLister, _ := store.(consoleWorkspaceLister)
	apiKeyCounter, _ := store.(consoleAPIKeyOrganizationCounter)
	return func(w http.ResponseWriter, r *http.Request) {
		orgUUID, ok := visibleOrgUUID(w, r)
		if !ok {
			return
		}
		if workspaceLister == nil {
			internalError(w, "failed to list workspaces")
			return
		}
		principal, _ := auth.PrincipalFromContext(r.Context())
		includeArchived := r.URL.Query().Get("include_archived") == "true" && principal.WorkspaceAccess.ManageOrganization()
		workspaces, err := workspaceLister.ListConsoleWorkspaces(r.Context(), orgUUID, includeArchived)
		if err != nil {
			internalError(w, "failed to list workspaces")
			return
		}
		workspaces, err = accessibleConsoleWorkspaces(r, store, workspaces)
		if err != nil {
			internalError(w, "failed to resolve workspace access")
			return
		}
		apiKeyCounts := map[string]int{}
		if apiKeyCounter != nil {
			apiKeyCounts, err = apiKeyCounter.CountConsoleAPIKeysByOrganization(r.Context(), orgUUID)
			if err != nil {
				internalError(w, "failed to count workspace api keys")
				return
			}
		}
		out := make([]map[string]any, 0, len(workspaces))
		for _, workspace := range workspaces {
			entry := formatConsoleWorkspace(workspace)
			entry["api_keys_count"] = apiKeyCounts[workspace.UUID]
			out = append(out, entry)
		}
		writeJSON(w, http.StatusOK, out)
	}
}

func handleCreateConsoleWorkspace(store OrganizationStore) http.HandlerFunc {
	workspaceCreator, _ := store.(consoleWorkspaceCreator)
	return func(w http.ResponseWriter, r *http.Request) {
		if !requireOrganizationAdministrator(w, r) {
			return
		}
		orgUUID, ok := visibleOrgUUID(w, r)
		if !ok {
			return
		}
		if workspaceCreator == nil {
			internalError(w, "failed to create workspace")
			return
		}
		body, err := readRequiredJSON[createConsoleWorkspaceRequest](r, false)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "workspace name is required"})
			return
		}
		name := strings.TrimSpace(body.Name)
		if strings.EqualFold(name, "default") {
			defaultWorkspaceNameReserved(w)
			return
		}
		if name == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "workspace name is required"})
			return
		}
		displayColor := strings.TrimSpace(body.DisplayColor)
		if displayColor == "" {
			displayColor = strings.TrimSpace(body.Color)
		}
		if displayColor == "" {
			displayColor = "#9B87F5"
		}
		workspace, err := workspaceCreator.CreateConsoleWorkspace(r.Context(), CreateConsoleWorkspaceInput{
			OrgUUID:       orgUUID,
			Name:          name,
			DisplayColor:  displayColor,
			Color:         displayColor,
			DataResidency: normalizeConsoleWorkspaceDataResidency(body.DataResidency),
		})
		if errors.Is(err, db.ErrDuplicate) {
			workspaceAlreadyExists(w)
			return
		}
		if err != nil {
			internalError(w, "failed to create workspace")
			return
		}
		writeJSON(w, http.StatusOK, formatConsoleWorkspace(workspace))
	}
}

type updateConsoleWorkspaceRequest struct {
	Name         string `json:"name"`
	DisplayColor string `json:"display_color"`
	Color        string `json:"color"`
}

func handleUpdateConsoleWorkspace(store OrganizationStore) http.HandlerFunc {
	workspaceUpdater, _ := store.(consoleWorkspaceUpdater)
	return func(w http.ResponseWriter, r *http.Request) {
		if !requireOrganizationAdministrator(w, r) {
			return
		}
		orgUUID, ok := visibleOrgUUID(w, r)
		if !ok {
			return
		}
		if workspaceUpdater == nil {
			internalError(w, "failed to update workspace")
			return
		}
		body, err := readRequiredJSON[updateConsoleWorkspaceRequest](r, false)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "workspace name is required"})
			return
		}
		name := strings.TrimSpace(body.Name)
		if name == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "workspace name is required"})
			return
		}
		if strings.EqualFold(name, "default") {
			defaultWorkspaceNameReserved(w)
			return
		}
		displayColor := strings.TrimSpace(body.DisplayColor)
		if displayColor == "" {
			displayColor = strings.TrimSpace(body.Color)
		}
		workspace, err := workspaceUpdater.UpdateConsoleWorkspace(
			r.Context(), orgUUID, chi.URLParam(r, "workspaceId"), name, displayColor,
		)
		if errors.Is(err, db.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "workspace_not_found"})
			return
		}
		if errors.Is(err, db.ErrDuplicate) {
			workspaceAlreadyExists(w)
			return
		}
		if err != nil {
			internalError(w, "failed to update workspace")
			return
		}
		writeJSON(w, http.StatusOK, formatConsoleWorkspace(workspace))
	}
}

func handleArchiveConsoleWorkspace(store OrganizationStore) http.HandlerFunc {
	workspaceArchiver, _ := store.(consoleWorkspaceArchiver)
	return func(w http.ResponseWriter, r *http.Request) {
		if !requireOrganizationAdministrator(w, r) {
			return
		}
		orgUUID, ok := visibleOrgUUID(w, r)
		if !ok {
			return
		}
		if workspaceArchiver == nil {
			internalError(w, "failed to archive workspace")
			return
		}
		workspace, err := workspaceArchiver.ArchiveConsoleWorkspace(
			r.Context(), orgUUID, chi.URLParam(r, "workspaceId"),
		)
		if errors.Is(err, db.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "workspace_not_found"})
			return
		}
		if err != nil {
			internalError(w, "failed to archive workspace")
			return
		}
		writeJSON(w, http.StatusOK, formatConsoleWorkspace(workspace))
	}
}

func handleListConsoleAPIKeys(store OrganizationStore, logger *slog.Logger) http.HandlerFunc {
	apiKeyStore, _ := store.(consoleAPIKeyStore)
	return func(w http.ResponseWriter, r *http.Request) {
		orgUUID, ok := visibleOrgUUID(w, r)
		if !ok {
			return
		}
		if !requireOrganizationAdministrator(w, r) {
			return
		}
		if apiKeyStore == nil {
			internalError(w, "failed to list api keys")
			return
		}
		keys, err := apiKeyStore.ListConsoleAPIKeys(r.Context(), orgUUID, nil)
		if err != nil {
			logConsoleAPIKeyFailure(r, logger, "failed to list api keys", err, orgUUID, "")
			internalError(w, "failed to list api keys")
			return
		}
		writeJSON(w, http.StatusOK, formatConsoleAPIKeys(keys))
	}
}

func handleListConsoleWorkspaceAPIKeys(store OrganizationStore, logger *slog.Logger) http.HandlerFunc {
	apiKeyStore, _ := store.(consoleAPIKeyStore)
	workspaceLister, _ := store.(consoleWorkspaceLister)
	return func(w http.ResponseWriter, r *http.Request) {
		orgUUID, ok := visibleOrgUUID(w, r)
		if !ok {
			return
		}
		workspaceScope, ok := consoleWorkspaceScopeFromRequest(w, r, workspaceLister, orgUUID)
		if !ok {
			return
		}
		if apiKeyStore == nil {
			internalError(w, "failed to list api keys")
			return
		}
		keys, err := apiKeyStore.ListConsoleAPIKeys(r.Context(), orgUUID, &workspaceScope.UUID)
		if err != nil {
			logConsoleAPIKeyFailure(r, logger, "failed to list api keys", err, orgUUID, workspaceScope.UUID)
			internalError(w, "failed to list api keys")
			return
		}
		writeJSON(w, http.StatusOK, formatConsoleAPIKeys(keys))
	}
}

func handleCreateConsoleWorkspaceAPIKey(store OrganizationStore, logger *slog.Logger) http.HandlerFunc {
	apiKeyStore, _ := store.(consoleAPIKeyStore)
	workspaceLister, _ := store.(consoleWorkspaceLister)
	return func(w http.ResponseWriter, r *http.Request) {
		orgUUID, ok := visibleOrgUUID(w, r)
		if !ok {
			return
		}
		workspaceScope, ok := consoleWorkspaceScopeFromRequest(w, r, workspaceLister, orgUUID)
		if !ok {
			return
		}
		if apiKeyStore == nil {
			internalError(w, "failed to create api key")
			return
		}
		body, err := readRequiredJSON[createConsoleAPIKeyRequest](r, true)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error":   "invalid_request",
				"message": "request body must match CreateConsoleAPIKeyRequest",
			})
			return
		}
		name := strings.TrimSpace(body.Name)
		if name == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error":   "invalid_request",
				"message": "name is required",
			})
			return
		}
		if len(name) > 500 {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error":   "invalid_request",
				"message": "name must be 500 characters or fewer",
			})
			return
		}
		expiresAt, err := parseConsoleAPIKeyExpiresAt(body.ExpiresAt)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error":   "invalid_request",
				"message": "expires_at must be an RFC3339 timestamp or null",
			})
			return
		}
		principal, _ := auth.PrincipalFromContext(r.Context())
		createdByUserUUID, err := ResolveConsoleAPIKeyCreator(r.Context(), store, principal)
		if err != nil {
			logConsoleAPIKeyFailure(r, logger, "failed to resolve api key creator", err, orgUUID, workspaceScope.UUID)
			internalError(w, "failed to resolve api key creator")
			return
		}
		result, err := apiKeyStore.CreateConsoleAPIKey(r.Context(), CreateConsoleAPIKeyInput{
			OrgUUID:            orgUUID,
			WorkspaceUUID:      workspaceScope.UUID,
			WorkspaceDisplayID: workspaceScope.DisplayID,
			Name:               name,
			ExpiresAt:          expiresAt,
			CreatedByUserUUID:  createdByUserUUID,
			RuntimeUserUUID:    principal.RuntimeUserUUID(),
		})
		if err != nil {
			logConsoleAPIKeyFailure(r, logger, "failed to create api key", err, orgUUID, workspaceScope.UUID)
			internalError(w, "failed to create api key")
			return
		}
		response := formatConsoleAPIKey(result.APIKey)
		response["raw_key"] = result.RawKey
		writeJSON(w, http.StatusOK, response)
	}
}

func handleUpdateConsoleWorkspaceAPIKey(store OrganizationStore, logger *slog.Logger) http.HandlerFunc {
	apiKeyStore, _ := store.(consoleAPIKeyStore)
	workspaceLister, _ := store.(consoleWorkspaceLister)
	return func(w http.ResponseWriter, r *http.Request) {
		orgUUID, ok := visibleOrgUUID(w, r)
		if !ok {
			return
		}
		workspaceScope, ok := consoleWorkspaceScopeFromRequest(w, r, workspaceLister, orgUUID)
		if !ok {
			return
		}
		apiKeyID := strings.TrimSpace(chi.URLParam(r, "apiKeyId"))
		if apiKeyID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error":   "invalid_request",
				"message": "api_key_id is required",
			})
			return
		}
		if apiKeyStore == nil {
			internalError(w, "failed to update api key")
			return
		}
		body, err := readRequiredJSON[updateConsoleAPIKeyRequest](r, true)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error":   "invalid_request",
				"message": "request body must match UpdateConsoleAPIKeyRequest",
			})
			return
		}
		status := normalizeConsoleAPIKeyStatus(body.Status)
		if status == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error":   "invalid_request",
				"message": "status must be active, inactive, or archived",
			})
			return
		}
		key, err := apiKeyStore.UpdateConsoleAPIKeyStatus(r.Context(), UpdateConsoleAPIKeyStatusInput{
			OrgUUID:       orgUUID,
			WorkspaceUUID: workspaceScope.UUID,
			APIKeyID:      apiKeyID,
			Status:        status,
		})
		if err != nil {
			if errors.Is(err, ErrNotFound) {
				writeJSON(w, http.StatusNotFound, map[string]any{"error": "api_key_not_found"})
				return
			}
			logConsoleAPIKeyFailure(r, logger, "failed to update api key", err, orgUUID, workspaceScope.UUID)
			internalError(w, "failed to update api key")
			return
		}
		writeJSON(w, http.StatusOK, formatConsoleAPIKey(key))
	}
}

func handleGetConsoleWorkspaceAPIKeyPolicy(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"max_api_key_age_hours": nil,
	})
}

func handleCountConsoleWorkspaceAPIKeys(store OrganizationStore, logger *slog.Logger) http.HandlerFunc {
	apiKeyStore, _ := store.(consoleAPIKeyStore)
	workspaceLister, _ := store.(consoleWorkspaceLister)
	return func(w http.ResponseWriter, r *http.Request) {
		orgUUID, ok := visibleOrgUUID(w, r)
		if !ok {
			return
		}
		workspaceScope, ok := consoleWorkspaceScopeFromRequest(w, r, workspaceLister, orgUUID)
		if !ok {
			return
		}
		if apiKeyStore == nil {
			internalError(w, "failed to count api keys")
			return
		}
		count, err := apiKeyStore.CountConsoleAPIKeys(r.Context(), orgUUID, workspaceScope.UUID)
		if err != nil {
			logConsoleAPIKeyFailure(r, logger, "failed to count api keys", err, orgUUID, workspaceScope.UUID)
			internalError(w, "failed to count api keys")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"count": count})
	}
}

type resolvedConsoleWorkspace struct {
	scope      WorkspaceScope
	externalID string
	isDefault  bool
	access     auth.WorkspaceAccess
}

func consoleWorkspaceScopeFromRequest(
	w http.ResponseWriter,
	r *http.Request,
	lister consoleWorkspaceLister,
	orgUUID string,
) (WorkspaceScope, bool) {
	resolved, ok := resolveConsoleWorkspaceFromRequest(w, r, lister, orgUUID)
	return resolved.scope, ok
}

func resolveConsoleWorkspaceFromRequest(
	w http.ResponseWriter,
	r *http.Request,
	lister consoleWorkspaceLister,
	orgUUID string,
) (resolvedConsoleWorkspace, bool) {
	workspaceReference := strings.TrimSpace(chi.URLParam(r, "workspaceId"))
	if workspaceReference == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error":   "invalid_request",
			"message": "workspace_id is required",
		})
		return resolvedConsoleWorkspace{}, false
	}
	if lister == nil {
		internalError(w, "failed to load workspaces")
		return resolvedConsoleWorkspace{}, false
	}
	if accessStore, ok := lister.(workspaceaccess.Store); ok {
		return resolveSingleConsoleWorkspaceScope(w, r, accessStore, orgUUID, workspaceReference)
	}
	workspaces, err := lister.ListConsoleWorkspaces(r.Context(), orgUUID, true)
	if err != nil {
		internalError(w, "failed to load workspaces")
		return resolvedConsoleWorkspace{}, false
	}
	if _, err := ResolveWorkspaceScope(workspaceReference, workspaces); err == nil {
		workspaceAccessDenied(w)
		return resolvedConsoleWorkspace{}, false
	}
	for _, workspace := range workspaces {
		matches := workspaceReference == workspace.UUID || workspaceReference == workspace.ExternalID ||
			(workspaceReference == defaultConsoleWorkspaceID && workspace.IsDefault)
		if matches && workspace.ArchivedAt != nil {
			workspaceAccessDenied(w)
			return resolvedConsoleWorkspace{}, false
		}
	}
	writeJSON(w, http.StatusNotFound, map[string]any{"error": "workspace not found"})
	return resolvedConsoleWorkspace{}, false
}

func resolveSingleConsoleWorkspaceScope(
	w http.ResponseWriter,
	r *http.Request,
	accessStore workspaceaccess.Store,
	orgUUID string,
	workspaceReference string,
) (resolvedConsoleWorkspace, bool) {
	principal, authenticated := auth.PrincipalFromContext(r.Context())
	if authenticated && principal.OrganizationUUID == orgUUID && principal.WorkspaceUUID != "" && principal.WorkspaceAccess.UseResources() {
		if scope, matched := matchedPrincipalWorkspaceScope(principal, workspaceReference); matched {
			return resolvedConsoleWorkspace{
				scope:      scope,
				externalID: principal.WorkspaceExternalID,
				isDefault:  principal.WorkspaceIsDefault,
				access:     principal.WorkspaceAccess,
			}, true
		}
	}
	workspace, err := accessStore.GetAdminWorkspace(r.Context(), orgUUID, workspaceReference)
	if errors.Is(err, db.ErrNotFound) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "workspace not found"})
		return resolvedConsoleWorkspace{}, false
	}
	if err != nil {
		internalError(w, "failed to load workspaces")
		return resolvedConsoleWorkspace{}, false
	}
	if workspaceReference == defaultConsoleWorkspaceID && !workspace.IsDefault {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "workspace not found"})
		return resolvedConsoleWorkspace{}, false
	}
	if workspace.OrganizationUUID != orgUUID || workspace.ArchivedAt != nil || !authenticated {
		workspaceAccessDenied(w)
		return resolvedConsoleWorkspace{}, false
	}
	access, accessErr := resolvePrincipalWorkspaceAccess(r.Context(), accessStore, principal, orgUUID, workspace)
	if accessErr != nil || !access.UseResources() {
		workspaceAccessDenied(w)
		return resolvedConsoleWorkspace{}, false
	}
	displayID := workspace.ExternalID
	if workspaceReference == defaultConsoleWorkspaceID {
		displayID = defaultConsoleWorkspaceID
	} else if displayID == "" {
		displayID = workspace.UUID
	}
	return resolvedConsoleWorkspace{
		scope:      WorkspaceScope{UUID: workspace.UUID, DisplayID: displayID},
		externalID: workspace.ExternalID,
		isDefault:  workspace.IsDefault,
		access:     access,
	}, true
}

func resolvePrincipalWorkspaceAccess(
	ctx context.Context,
	accessStore workspaceaccess.Store,
	principal auth.Principal,
	orgUUID string,
	workspace db.AdminWorkspace,
) (auth.WorkspaceAccess, error) {
	if principal.OrganizationUUID == orgUUID && principal.WorkspaceAccess.OrganizationRole != "" {
		if principal.PlatformOrganizationAdmin(orgUUID) {
			access, err := workspaceaccess.Effective("admin", workspace.IsDefault, "")
			access.Source = string(auth.OrganizationAccessPlatformAdmin)
			return access, err
		}
		if workspace.IsDefault || principal.WorkspaceAccess.OrganizationRole == "admin" {
			return workspaceaccess.Effective(principal.WorkspaceAccess.OrganizationRole, workspace.IsDefault, "")
		}
		if principal.UserUUID != "" {
			explicitRole := ""
			member, memberErr := accessStore.GetAdminWorkspaceMember(ctx, orgUUID, workspace.UUID, principal.UserUUID)
			if memberErr != nil && !errors.Is(memberErr, db.ErrNotFound) {
				return auth.WorkspaceAccess{}, memberErr
			}
			if memberErr == nil && member.UserUUID == principal.UserUUID && member.WorkspaceUUID == workspace.UUID {
				explicitRole = member.WorkspaceRole
			}
			return workspaceaccess.Effective(principal.WorkspaceAccess.OrganizationRole, workspace.IsDefault, explicitRole)
		}
	}
	return workspaceaccess.New(accessStore).ResolvePrincipalWorkspace(ctx, principal, workspace)
}

func matchedPrincipalWorkspaceScope(principal auth.Principal, workspaceReference string) (WorkspaceScope, bool) {
	if workspaceReference == "" || workspaceReference == defaultConsoleWorkspaceID || isUUIDWorkspaceReference(workspaceReference) {
		return WorkspaceScope{}, false
	}
	if principal.WorkspaceExternalID != "" && workspaceReference == principal.WorkspaceExternalID {
		return WorkspaceScope{UUID: principal.WorkspaceUUID, DisplayID: workspaceReference}, true
	}
	return WorkspaceScope{}, false
}

func isUUIDWorkspaceReference(value string) bool {
	parsed, err := uuid.Parse(value)
	return err == nil && parsed != uuid.Nil()
}

func parseConsoleAPIKeyExpiresAt(raw *string) (*time.Time, error) {
	if raw == nil {
		return nil, nil
	}
	trimmed := strings.TrimSpace(*raw)
	if trimmed == "" {
		return nil, nil
	}
	parsed, err := time.Parse(time.RFC3339Nano, trimmed)
	if err != nil {
		parsed, err = time.Parse(time.RFC3339, trimmed)
		if err != nil {
			return nil, err
		}
	}
	parsed = parsed.UTC().Truncate(time.Millisecond)
	return &parsed, nil
}

func normalizeConsoleAPIKeyStatus(status string) string {
	switch strings.TrimSpace(strings.ToLower(status)) {
	case "active", "inactive", "archived":
		return strings.TrimSpace(strings.ToLower(status))
	default:
		return ""
	}
}

func normalizeConsoleWorkspaceDataResidency(value any) *string {
	switch typed := value.(type) {
	case string:
		trimmed := strings.TrimSpace(typed)
		if trimmed != "" {
			return &trimmed
		}
	case map[string]any:
		workspaceGeo, _ := typed["workspace_geo"].(string)
		workspaceGeo = strings.TrimSpace(workspaceGeo)
		if workspaceGeo != "" {
			return &workspaceGeo
		}
	}
	return nil
}

func formatConsoleAPIKeys(keys []ConsoleAPIKey) []map[string]any {
	out := make([]map[string]any, 0, len(keys))
	for _, key := range keys {
		out = append(out, formatConsoleAPIKey(key))
	}
	return out
}

func formatConsoleAPIKey(key ConsoleAPIKey) map[string]any {
	status := key.Status
	if status == "" {
		status = "active"
		if key.ArchivedAt != nil {
			status = "archived"
		}
	}
	var createdBy any
	if key.CreatedByUserUUID != nil && strings.TrimSpace(*key.CreatedByUserUUID) != "" {
		creator := map[string]any{
			"id":   strings.TrimSpace(*key.CreatedByUserUUID),
			"type": "user",
		}
		if key.CreatedByName != "" {
			creator["name"] = key.CreatedByName
		}
		if key.CreatedByEmail != "" {
			creator["email"] = key.CreatedByEmail
		}
		createdBy = creator
	}
	var workspaceID any = key.WorkspaceDisplayID
	if key.WorkspaceDisplayID == defaultConsoleWorkspaceID {
		workspaceID = nil
	}
	return map[string]any{
		"type":               "api_key",
		"id":                 key.ID,
		"workspace_id":       workspaceID,
		"name":               key.Name,
		"key_prefix":         key.KeyPrefix,
		"key_suffix":         key.KeySuffix,
		"partial_key_hint":   key.KeyPrefix + "..." + key.KeySuffix,
		"created_by":         createdBy,
		"created_by_user_id": optionalStringValue(key.CreatedByUserUUID),
		"last_used_at":       optionalTimeString(key.LastUsedAt),
		"expires_at":         optionalTimeString(key.ExpiresAt),
		"archived_at":        optionalTimeString(key.ArchivedAt),
		"status":             status,
		"created_at":         isoTime(key.CreatedAt),
		"updated_at":         isoTime(key.UpdatedAt),
	}
}

func formatConsoleWorkspace(workspace ConsoleWorkspace) map[string]any {
	externalMapping := any(nil)
	if len(workspace.ExternalMapping) > 0 {
		externalMapping = workspace.ExternalMapping
	}
	tags := workspace.Tags
	if tags == nil {
		tags = map[string]string{}
	}
	displayColor := workspace.DisplayColor
	if displayColor == "" {
		displayColor = workspace.Color
	}
	if displayColor == "" {
		displayColor = "#9B87F5"
	}
	color := workspace.Color
	if color == "" {
		color = displayColor
	}
	return map[string]any{
		"id":                       workspace.ExternalID,
		"is_default":               workspace.IsDefault,
		"effective_role":           workspace.EffectiveRole,
		"role_source":              workspace.RoleSource,
		"type":                     "workspace",
		"name":                     workspace.Name,
		"display_color":            displayColor,
		"color":                    color,
		"created_at":               isoTime(workspace.CreatedAt),
		"updated_at":               isoTime(workspace.UpdatedAt),
		"tags":                     tags,
		"external_mapping":         externalMapping,
		"data_residency":           formatConsoleWorkspaceDataResidency(workspace),
		"external_key_id":          optionalStringValue(workspace.ExternalKeyID),
		"compartment_id":           workspace.ExternalID,
		"inference_data_retention": false,
		"archived_at":              optionalTimeString(workspace.ArchivedAt),
	}
}

func formatConsoleWorkspaceDataResidency(workspace ConsoleWorkspace) any {
	settings := workspace.DataResidencySettings
	if settings == nil && workspace.DataResidency != nil {
		settings = &ConsoleWorkspaceDataResidency{WorkspaceGeo: *workspace.DataResidency}
	}
	if settings == nil {
		return nil
	}
	workspaceGeo := strings.TrimSpace(settings.WorkspaceGeo)
	if workspaceGeo == "" && workspace.DataResidency != nil {
		workspaceGeo = strings.TrimSpace(*workspace.DataResidency)
	}
	if workspaceGeo == "" {
		return nil
	}
	allowedInferenceGeos := strings.TrimSpace(settings.AllowedInferenceGeos)
	if allowedInferenceGeos == "" {
		allowedInferenceGeos = "unrestricted"
	}
	defaultInferenceGeo := strings.TrimSpace(settings.DefaultInferenceGeo)
	if defaultInferenceGeo == "" {
		defaultInferenceGeo = "global"
	}
	return map[string]any{
		"workspace_geo":          workspaceGeo,
		"allowed_inference_geos": allowedInferenceGeos,
		"default_inference_geo":  defaultInferenceGeo,
	}
}
