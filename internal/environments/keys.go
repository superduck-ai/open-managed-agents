package environments

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
	"github.com/superduck-ai/open-managed-agents/internal/ids"
)

type environmentWhoamiResponse struct {
	Type             string `json:"type"`
	OrganizationUUID string `json:"organization_uuid"`
	EnvironmentID    string `json:"environment_id"`
	WorkspaceID      string `json:"workspace_id,omitempty"`
}

type environmentKeyResponse struct {
	ID            string  `json:"id"`
	Type          string  `json:"type"`
	EnvironmentID string  `json:"environment_id"`
	Status        string  `json:"status"`
	CreatedAt     string  `json:"created_at"`
	LastUsedAt    *string `json:"last_used_at,omitempty"`
	Key           string  `json:"key,omitempty"`
	AccessToken   string  `json:"access_token,omitempty"`
}

type environmentKeyListResponse struct {
	Data []environmentKeyResponse `json:"data"`
}

type environmentKeyDeleteResponse struct {
	ID            string `json:"id"`
	Type          string `json:"type"`
	EnvironmentID string `json:"environment_id"`
	Status        string `json:"status"`
}

func (h *Handler) whoamiRoute(w http.ResponseWriter, r *http.Request) error {
	principal, ok := auth.PrincipalFromContext(r.Context())
	if !ok {
		return environmentAuthenticationRequired()
	}
	if principal.CredentialType != auth.CredentialTypeEnvironmentKey {
		return environmentKeyCredentialRequired()
	}
	httpapi.WriteJSON(w, http.StatusOK, environmentWhoamiResponse{
		Type:             "environment_whoami",
		OrganizationUUID: principal.OrganizationUUID,
		EnvironmentID:    principal.EnvironmentExternalID,
		WorkspaceID:      principal.WorkspaceExternalID,
	})
	return nil
}

func (h *Handler) listKeysRoute(w http.ResponseWriter, r *http.Request) error {
	principal, err := requireWorkspaceCredential(r)
	if err != nil {
		return err
	}
	environmentID := chi.URLParam(r, "environment_id")
	if _, err := h.db.GetEnvironment(r.Context(), principal.WorkspaceUUID, environmentID); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return environmentNotFound(environmentID, err)
		}
		return internalError("Could not retrieve environment", fmt.Errorf("retrieve environment %q for keys list: %w", environmentID, err))
	}
	keys, err := h.db.ListEnvironmentKeys(r.Context(), principal.WorkspaceUUID, environmentID)
	if err != nil {
		return internalError("Could not list environment keys", fmt.Errorf("list keys for environment %q: %w", environmentID, err))
	}
	data := make([]environmentKeyResponse, len(keys))
	for i, key := range keys {
		data[i] = responseFromEnvironmentKey(key, "")
	}
	httpapi.WriteJSON(w, http.StatusOK, environmentKeyListResponse{Data: data})
	return nil
}

func (h *Handler) createKeyRoute(w http.ResponseWriter, r *http.Request) error {
	principal, err := requireWorkspaceCredential(r)
	if err != nil {
		return err
	}
	environmentID := chi.URLParam(r, "environment_id")
	env, err := h.db.GetEnvironment(r.Context(), principal.WorkspaceUUID, environmentID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return environmentNotFound(environmentID, err)
		}
		return internalError("Could not retrieve environment", fmt.Errorf("retrieve environment %q for key creation: %w", environmentID, err))
	}
	if env.ArchivedAt != nil {
		return environmentArchivedCannotIssueKey()
	}
	keyExternalID, err := ids.New("envkey_")
	if err != nil {
		return internalError("Could not create environment key", fmt.Errorf("generate environment key id: %w", err))
	}
	secret, err := newEnvironmentKeySecret()
	if err != nil {
		return internalError("Could not create environment key", fmt.Errorf("generate environment key secret: %w", err))
	}
	record := db.EnvironmentKey{
		ExternalID:            keyExternalID,
		OrganizationUUID:      env.OrganizationUUID,
		WorkspaceUUID:         env.WorkspaceUUID,
		EnvironmentUUID:       env.UUID,
		EnvironmentExternalID: env.ExternalID,
		Status:                "active",
	}
	if err := h.db.CreateEnvironmentKey(r.Context(), record, auth.HashAPIKey(secret)); err != nil {
		return internalError("Could not create environment key", fmt.Errorf("persist environment key for %q: %w", environmentID, err))
	}
	stored, err := h.db.ListEnvironmentKeys(r.Context(), principal.WorkspaceUUID, environmentID)
	if err == nil {
		for _, item := range stored {
			if item.ExternalID == keyExternalID {
				record = item
				break
			}
		}
	}
	httpapi.WriteJSON(w, http.StatusOK, responseFromEnvironmentKey(record, secret))
	return nil
}

func (h *Handler) revokeKeyRoute(w http.ResponseWriter, r *http.Request) error {
	principal, err := requireWorkspaceCredential(r)
	if err != nil {
		return err
	}
	environmentID := chi.URLParam(r, "environment_id")
	keyID := chi.URLParam(r, "key_id")
	if _, err := h.db.GetEnvironment(r.Context(), principal.WorkspaceUUID, environmentID); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return environmentNotFound(environmentID, err)
		}
		return internalError("Could not retrieve environment", fmt.Errorf("retrieve environment %q for key revoke: %w", environmentID, err))
	}
	if err := h.db.RevokeEnvironmentKey(r.Context(), principal.WorkspaceUUID, environmentID, keyID); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return environmentKeyNotFound(keyID, err)
		}
		return internalError("Could not revoke environment key", fmt.Errorf("revoke key %q for environment %q: %w", keyID, environmentID, err))
	}
	httpapi.WriteJSON(w, http.StatusOK, environmentKeyDeleteResponse{
		ID:            keyID,
		Type:          "environment_key_revoked",
		EnvironmentID: environmentID,
		Status:        "revoked",
	})
	return nil
}

func responseFromEnvironmentKey(key db.EnvironmentKey, secret string) environmentKeyResponse {
	createdAt := ""
	if !key.CreatedAt.IsZero() {
		createdAt = formatTime(key.CreatedAt)
	}
	return environmentKeyResponse{
		ID:            key.ExternalID,
		Type:          "environment_key",
		EnvironmentID: key.EnvironmentExternalID,
		Status:        key.Status,
		CreatedAt:     createdAt,
		LastUsedAt:    optionalTime(key.LastUsedAt),
		Key:           secret,
		AccessToken:   secret,
	}
}

func newEnvironmentKeySecret() (string, error) {
	buf := make([]byte, 48)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "sk-ant-oat01-" + base64.RawURLEncoding.EncodeToString(buf), nil
}
