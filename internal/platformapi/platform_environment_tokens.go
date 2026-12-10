package platformapi

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/ids"
)

const platformEnvironmentTokenExpirySeconds = 60 * 60 * 24 * 365

type EnvironmentKeyStore interface {
	GetEnvironment(ctx context.Context, workspaceUUID string, externalID string) (db.Environment, error)
	CreateEnvironmentKey(ctx context.Context, key db.EnvironmentKey, keyHash string) error
	ListEnvironmentKeys(ctx context.Context, workspaceUUID string, environmentExternalID string) ([]db.EnvironmentKey, error)
	RevokeEnvironmentKey(ctx context.Context, workspaceUUID string, environmentExternalID string, externalID string) error
}

type platformEnvironmentToken struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	Status     string  `json:"status"`
	CreatedAt  string  `json:"created_at"`
	ExpiresAt  string  `json:"expires_at"`
	LastUsedAt *string `json:"last_used_at,omitempty"`
}

type platformEnvironmentTokenPagination struct {
	Total   int  `json:"total"`
	Limit   int  `json:"limit"`
	Offset  int  `json:"offset"`
	HasMore bool `json:"has_more"`
}

type platformEnvironmentTokenListResponse struct {
	Data       []platformEnvironmentToken         `json:"data"`
	Pagination platformEnvironmentTokenPagination `json:"pagination"`
}

func RegisterOrganizationOAuthEnvironmentRoutes(r chi.Router, store EnvironmentKeyStore) {
	r.Get("/environments/{environmentId}/tokens", handleListPlatformEnvironmentTokens(store))
	r.Post("/environments/{environmentId}/tokens", handleCreatePlatformEnvironmentToken(store))
	r.Delete("/environments/{environmentId}/tokens/{tokenId}", handleRevokePlatformEnvironmentToken(store))
}

func handleListPlatformEnvironmentTokens(store EnvironmentKeyStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := visibleOrgUUID(w, r); !ok {
			return
		}
		if store == nil {
			internalError(w, "environment token store unavailable")
			return
		}
		principal, ok := auth.PrincipalFromContext(r.Context())
		if !ok || principal.WorkspaceUUID == "" {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "authentication required"})
			return
		}
		envID := chi.URLParam(r, "environmentId")
		if _, err := store.GetEnvironment(r.Context(), principal.WorkspaceUUID, envID); err != nil {
			if errors.Is(err, db.ErrNotFound) {
				writeJSON(w, http.StatusNotFound, map[string]any{"error": "environment not found"})
				return
			}
			internalError(w, "failed to load environment")
			return
		}
		keys, err := store.ListEnvironmentKeys(r.Context(), principal.WorkspaceUUID, envID)
		if err != nil {
			internalError(w, "failed to list environment tokens")
			return
		}
		tokens := make([]platformEnvironmentToken, 0, len(keys))
		for _, key := range keys {
			expiresAt := key.CreatedAt.Add(time.Duration(platformEnvironmentTokenExpirySeconds) * time.Second)
			var lastUsed *string
			if key.LastUsedAt != nil {
				formatted := formatJSISOString(*key.LastUsedAt)
				lastUsed = &formatted
			}
			tokens = append(tokens, platformEnvironmentToken{
				ID:         key.ExternalID,
				Name:       key.ExternalID,
				Status:     key.Status,
				CreatedAt:  formatJSISOString(key.CreatedAt),
				ExpiresAt:  formatJSISOString(expiresAt),
				LastUsedAt: lastUsed,
			})
		}
		writeJSON(w, http.StatusOK, platformEnvironmentTokenListResponse{
			Data: tokens,
			Pagination: platformEnvironmentTokenPagination{
				Total:   len(tokens),
				Limit:   100,
				Offset:  0,
				HasMore: false,
			},
		})
	}
}

func handleCreatePlatformEnvironmentToken(store EnvironmentKeyStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := visibleOrgUUID(w, r); !ok {
			return
		}
		if store == nil {
			internalError(w, "environment token store unavailable")
			return
		}
		principal, ok := auth.PrincipalFromContext(r.Context())
		if !ok || principal.WorkspaceUUID == "" {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "authentication required"})
			return
		}
		envID := chi.URLParam(r, "environmentId")
		env, err := store.GetEnvironment(r.Context(), principal.WorkspaceUUID, envID)
		if err != nil {
			if errors.Is(err, db.ErrNotFound) {
				writeJSON(w, http.StatusNotFound, map[string]any{"error": "environment not found"})
				return
			}
			internalError(w, "failed to load environment")
			return
		}
		if env.ArchivedAt != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "archived environment cannot issue tokens"})
			return
		}
		externalID, err := ids.New("envkey_")
		if err != nil {
			internalError(w, "failed to create environment token")
			return
		}
		accessToken, err := newPlatformEnvironmentAccessToken()
		if err != nil {
			internalError(w, "failed to create environment token")
			return
		}
		keyRecord := db.EnvironmentKey{
			ExternalID:            externalID,
			OrganizationUUID:      env.OrganizationUUID,
			WorkspaceUUID:         env.WorkspaceUUID,
			EnvironmentUUID:       env.UUID,
			EnvironmentExternalID: env.ExternalID,
			Status:                "active",
		}
		if err := store.CreateEnvironmentKey(r.Context(), keyRecord, auth.HashAPIKey(accessToken)); err != nil {
			internalError(w, "failed to persist environment token")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"id":           externalID,
			"access_token": accessToken,
			"expires_in":   platformEnvironmentTokenExpirySeconds,
			"authorization_details": []map[string]any{
				{
					"type":           "ccr_env",
					"actions":        []string{"poll", "list", "stats"},
					"environment_id": env.ExternalID,
				},
			},
		})
	}
}

func handleRevokePlatformEnvironmentToken(store EnvironmentKeyStore) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := visibleOrgUUID(w, r); !ok {
			return
		}
		if store == nil {
			internalError(w, "environment token store unavailable")
			return
		}
		principal, ok := auth.PrincipalFromContext(r.Context())
		if !ok || principal.WorkspaceUUID == "" {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "authentication required"})
			return
		}
		envID := chi.URLParam(r, "environmentId")
		tokenID := chi.URLParam(r, "tokenId")
		if err := store.RevokeEnvironmentKey(r.Context(), principal.WorkspaceUUID, envID, tokenID); err != nil {
			if errors.Is(err, db.ErrNotFound) {
				writeJSON(w, http.StatusNotFound, map[string]any{"error": "environment token not found"})
				return
			}
			internalError(w, "failed to revoke environment token")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"id":             tokenID,
			"environment_id": envID,
			"status":         "revoked",
		})
	}
}

func newPlatformEnvironmentAccessToken() (string, error) {
	buf := make([]byte, 48)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "sk-ant-oat01-" + base64.RawURLEncoding.EncodeToString(buf), nil
}
