package files

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
)

const maxConsoleFileSearchLength = 256

type consoleFileLister interface {
	ListConsoleFilesPage(context.Context, db.ListConsoleFilesPageParams) ([]db.FileRecord, bool, error)
}

type consoleFileCursorPayload struct {
	CreatedAt string `json:"created_at"`
	UUID      string `json:"uuid"`
}

type consoleFilePageResponse struct {
	Data     []fileMetadata `json:"data"`
	NextPage *string        `json:"next_page"`
}

func (h *Handler) ConsoleList() http.HandlerFunc {
	return h.consoleList(h.db)
}

func (h *Handler) consoleList(store consoleFileLister) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		principal, ok := auth.PrincipalFromContext(r.Context())
		if !ok {
			httpapi.WriteError(w, r, missingConsoleAuthError())
			return
		}
		if principal.CredentialType != auth.CredentialTypePlatformSession || principal.WorkspaceUUID == "" {
			httpapi.WriteError(w, r, consoleSessionRequiredError())
			return
		}
		limit, err := parseConsoleFileLimit(r)
		if err != nil {
			httpapi.WriteError(w, r, err)
			return
		}
		cursor, err := decodeConsoleFileCursor(r.URL.Query().Get("page"))
		if err != nil {
			httpapi.WriteError(w, r, err)
			return
		}
		search := strings.TrimSpace(r.URL.Query().Get("search"))
		if utf8.RuneCountInString(search) > maxConsoleFileSearchLength {
			httpapi.WriteError(w, r, invalidConsoleSearchError())
			return
		}
		records, hasMore, listErr := store.ListConsoleFilesPage(r.Context(), db.ListConsoleFilesPageParams{
			WorkspaceUUID: principal.WorkspaceUUID,
			Search:        search,
			Limit:         limit,
			Cursor:        cursor,
		})
		if listErr != nil {
			h.logger.ErrorContext(r.Context(), "list console files", "error", listErr)
			httpapi.WriteError(w, r, listConsoleFilesError())
			return
		}
		data := make([]fileMetadata, 0, len(records))
		for _, record := range records {
			data = append(data, metadataFromRecord(record))
		}
		var nextPage *string
		if hasMore && len(records) > 0 {
			value := encodeConsoleFileCursor(records[len(records)-1])
			nextPage = &value
		}
		httpapi.WriteJSON(w, http.StatusOK, consoleFilePageResponse{Data: data, NextPage: nextPage})
	}
}

func parseConsoleFileLimit(r *http.Request) (int, *httpapi.Error) {
	raw := strings.TrimSpace(r.URL.Query().Get("limit"))
	if raw == "" {
		return 20, nil
	}
	limit, err := strconv.Atoi(raw)
	if err != nil || limit < 1 || limit > 100 {
		return 0, invalidConsoleLimitError()
	}
	return limit, nil
}

func encodeConsoleFileCursor(record db.FileRecord) string {
	data, _ := json.Marshal(consoleFileCursorPayload{
		CreatedAt: record.CreatedAt.UTC().Format(time.RFC3339Nano),
		UUID:      record.UUID,
	})
	return base64.RawURLEncoding.EncodeToString(data)
}

func decodeConsoleFileCursor(raw string) (*db.FilePageCursor, *httpapi.Error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	data, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return nil, invalidFilePageError()
	}
	var payload consoleFileCursorPayload
	if err := json.Unmarshal(data, &payload); err != nil || payload.CreatedAt == "" {
		return nil, invalidFilePageError()
	}
	if _, err := uuid.Parse(payload.UUID); err != nil {
		return nil, invalidFilePageError()
	}
	createdAt, err := time.Parse(time.RFC3339Nano, payload.CreatedAt)
	if err != nil {
		return nil, invalidFilePageError()
	}
	return &db.FilePageCursor{CreatedAt: createdAt.UTC(), UUID: payload.UUID}, nil
}
