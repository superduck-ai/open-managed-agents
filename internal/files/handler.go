package files

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
	"uuid"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
	"github.com/superduck-ai/open-managed-agents/internal/ids"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
	"github.com/superduck-ai/open-managed-agents/internal/storage"

	"github.com/go-chi/chi/v5"
)

type Handler struct {
	cfg    config.Config
	db     *db.DB
	store  storage.ObjectStore
	logger *slog.Logger
	router chi.Router
}

type fileMetadata struct {
	ID           string         `json:"id"`
	Type         string         `json:"type"`
	Filename     string         `json:"filename"`
	MimeType     string         `json:"mime_type"`
	SizeBytes    int64          `json:"size_bytes"`
	CreatedAt    string         `json:"created_at"`
	Downloadable bool           `json:"downloadable"`
	Scope        map[string]any `json:"scope"`
}

type pageResponse struct {
	Data     []fileMetadata `json:"data"`
	HasMore  bool           `json:"has_more"`
	FirstID  *string        `json:"first_id"`
	LastID   *string        `json:"last_id"`
	NextPage *string        `json:"next_page"`
}

func NewHandler(cfg config.Config, database *db.DB, store storage.ObjectStore, logger *slog.Logger) *Handler {
	logger = logging.LoggerOrDefault(logger)
	h := &Handler{cfg: cfg, db: database, store: store, logger: logger}
	router := chi.NewRouter()
	router.NotFound(notFound)
	router.MethodNotAllowed(notFound)
	router.Post("/", h.upload)
	router.Get("/", h.list)
	fileRoutes := router.With(validateFileIDPath)
	fileRoutes.Get("/{file_id}", h.retrieveMetadataRoute)
	fileRoutes.Delete("/{file_id}", h.deleteRoute)
	fileRoutes.Get("/{file_id}/content", h.downloadRoute)
	h.router = router
	return h
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.router.ServeHTTP(w, r)
}

func notFound(w http.ResponseWriter, r *http.Request) {
	httpapi.WriteError(w, r, httpapi.NewError(http.StatusNotFound, "not_found_error", "Not found"))
}

func (h *Handler) upload(w http.ResponseWriter, r *http.Request) {
	principal, ok := auth.PrincipalFromContext(r.Context())
	if !ok {
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusUnauthorized, "authentication_error", "Missing API key"))
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, h.cfg.Storage.MaxFileBytes+1024*1024)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		status := http.StatusBadRequest
		message := "Expected multipart form data with a file field"
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			status = http.StatusRequestEntityTooLarge
			message = "File exceeds maximum size"
		}
		httpapi.WriteError(w, r, httpapi.NewError(status, "invalid_request_error", message))
		return
	}
	defer cleanupMultipart(r.MultipartForm)

	file, header, err := r.FormFile("file")
	if err != nil {
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusBadRequest, "invalid_request_error", "Missing required multipart field: file"))
		return
	}
	defer file.Close()

	filename := header.Filename
	if filename == "" {
		filename = "file"
	}
	if err := validateFilename(filename); err != nil {
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusBadRequest, "invalid_request_error", err.Error()))
		return
	}
	if header.Size > h.cfg.Storage.MaxFileBytes {
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusRequestEntityTooLarge, "invalid_request_error", "File exceeds maximum size"))
		return
	}
	fileExternalID, err := ids.New("file_")
	if err != nil {
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusInternalServerError, "api_error", "Could not generate file ID"))
		return
	}
	fileUUID := uuid.NewV4().String()
	contentType := detectContentType(header)
	objectKey := fmt.Sprintf("workspaces/%s/files/%s/%s", principal.WorkspaceUUID, fileUUID, sanitizeForKey(filename))

	hash := sha256.New()
	reader := io.TeeReader(file, hash)
	if _, err := h.store.Upload(r.Context(), objectKey, reader, storage.UploadOptions{Size: header.Size, ContentType: contentType}); err != nil {
		h.logger.ErrorContext(r.Context(), "put object", "error", err)
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusInternalServerError, "api_error", "Could not store file"))
		return
	}

	record := db.FileRecord{
		UUID:                fileUUID,
		ExternalID:          fileExternalID,
		WorkspaceUUID:       principal.WorkspaceUUID,
		Filename:            filename,
		MimeType:            contentType,
		SizeBytes:           header.Size,
		SHA256:              hex.EncodeToString(hash.Sum(nil)),
		S3Bucket:            h.store.Name(),
		S3Key:               objectKey,
		Downloadable:        false,
		CreatedByAPIKeyUUID: principal.APIKeyUUID,
		CreatedAt:           time.Now().UTC(),
	}
	if err := h.db.CreateFileIfWithinLimit(r.Context(), record, h.cfg.Storage.WorkspaceLimitBytes); err != nil {
		h.cleanupUploadedObjectAfterMetadataFailure(r.Context(), record)
		if errors.Is(err, db.ErrStorageLimitExceeded) {
			httpapi.WriteError(w, r, httpapi.NewError(http.StatusForbidden, "permission_error", "Workspace storage limit exceeded"))
			return
		}
		h.logger.ErrorContext(r.Context(), "create file metadata", "error", err)
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusInternalServerError, "api_error", "Could not create file metadata"))
		return
	}

	httpapi.WriteJSON(w, http.StatusOK, metadataFromRecord(record))
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	principal, ok := auth.PrincipalFromContext(r.Context())
	if !ok {
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusUnauthorized, "authentication_error", "Missing API key"))
		return
	}
	limit, err := parseLimit(r)
	if err != nil {
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusBadRequest, "invalid_request_error", err.Error()))
		return
	}
	afterID, beforeID, pageErr := parseFilePage(r)
	if pageErr != nil {
		httpapi.WriteError(w, r, pageErr)
		return
	}
	scopeID := r.URL.Query().Get("scope_id")

	records, hasMore, err := h.db.ListFilesPage(r.Context(), db.ListFilesPageParams{
		WorkspaceUUID: principal.WorkspaceUUID,
		ScopeID:       scopeID,
		AfterID:       afterID,
		BeforeID:      beforeID,
		Limit:         limit,
	})
	if err != nil {
		h.logger.ErrorContext(r.Context(), "list files", "error", err)
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusInternalServerError, "api_error", "Could not list files"))
		return
	}

	data := make([]fileMetadata, 0, len(records))
	for _, record := range records {
		data = append(data, metadataFromRecord(record))
	}
	var firstID, lastID *string
	if len(data) > 0 {
		firstID = &data[0].ID
		lastID = &data[len(data)-1].ID
	}
	var nextPage *string
	if hasMore && len(data) > 0 {
		cursor := filePageCursor{FileID: *lastID, ScopeID: scopeID}
		if beforeID != "" && afterID == "" {
			cursor.FileID = *firstID
			cursor.Before = true
		}
		value := encodeFilePage(cursor)
		nextPage = &value
	}
	httpapi.WriteJSON(w, http.StatusOK, pageResponse{Data: data, HasMore: hasMore, FirstID: firstID, LastID: lastID, NextPage: nextPage})
}

func (h *Handler) retrieveMetadataRoute(w http.ResponseWriter, r *http.Request) {
	h.retrieveMetadata(w, r, chi.URLParam(r, "file_id"))
}

func (h *Handler) deleteRoute(w http.ResponseWriter, r *http.Request) {
	h.delete(w, r, chi.URLParam(r, "file_id"))
}

func (h *Handler) downloadRoute(w http.ResponseWriter, r *http.Request) {
	h.download(w, r, chi.URLParam(r, "file_id"))
}

func (h *Handler) retrieveMetadata(w http.ResponseWriter, r *http.Request, fileID string) {
	principal, _ := auth.PrincipalFromContext(r.Context())
	record, err := h.db.GetFile(r.Context(), principal.WorkspaceUUID, fileID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			httpapi.WriteError(w, r, httpapi.NewError(http.StatusNotFound, "not_found_error", "File not found: "+fileID))
			return
		}
		h.logger.ErrorContext(r.Context(), "get file metadata", "error", err)
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusInternalServerError, "api_error", "Could not retrieve file metadata"))
		return
	}
	httpapi.WriteJSON(w, http.StatusOK, metadataFromRecord(record))
}

func (h *Handler) delete(w http.ResponseWriter, r *http.Request, fileID string) {
	principal, _ := auth.PrincipalFromContext(r.Context())
	record, err := h.db.GetFile(r.Context(), principal.WorkspaceUUID, fileID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			httpapi.WriteError(w, r, httpapi.NewError(http.StatusNotFound, "not_found_error", "File not found: "+fileID))
			return
		}
		h.logger.ErrorContext(r.Context(), "get file before delete", "error", err)
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusInternalServerError, "api_error", "Could not delete file"))
		return
	}
	if err := h.db.SoftDeleteFile(r.Context(), principal.WorkspaceUUID, fileID); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			httpapi.WriteError(w, r, httpapi.NewError(http.StatusNotFound, "not_found_error", "File not found: "+fileID))
			return
		}
		if errors.Is(err, db.ErrFileInUse) {
			httpapi.WriteError(w, r, httpapi.NewError(
				http.StatusConflict,
				"conflict_error",
				"File is referenced by an active session resource",
			))
			return
		}
		h.logger.ErrorContext(r.Context(), "soft delete file", "error", err)
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusInternalServerError, "api_error", "Could not delete file"))
		return
	}
	if err := h.store.Delete(r.Context(), record.S3Key, storage.DeleteOptions{}); err != nil {
		h.logger.ErrorContext(r.Context(), "delete object after soft delete", "file_id", fileID, "error", err)
		if enqueueErr := h.db.EnqueueObjectCleanupJob(r.Context(), record.WorkspaceUUID, record.S3Bucket, record.S3Key, record.ExternalID); enqueueErr != nil {
			h.logger.ErrorContext(r.Context(), "enqueue object cleanup", "file_id", fileID, "key", record.S3Key, "error", enqueueErr)
		}
	}
	if thumbnailKey := platformThumbnailKey(record); thumbnailKey != "" {
		if err := h.store.Delete(r.Context(), thumbnailKey, storage.DeleteOptions{}); err != nil {
			h.logger.ErrorContext(r.Context(), "delete thumbnail object after soft delete", "file_id", fileID, "key", thumbnailKey, "error", err)
			if enqueueErr := h.db.EnqueueObjectCleanupResourceJob(r.Context(), record.WorkspaceUUID, record.S3Bucket, thumbnailKey, "file_variant", record.ExternalID); enqueueErr != nil {
				h.logger.ErrorContext(r.Context(), "enqueue thumbnail cleanup", "file_id", fileID, "key", thumbnailKey, "error", enqueueErr)
			}
		}
	}
	httpapi.WriteJSON(w, http.StatusOK, map[string]string{"id": fileID, "type": "file_deleted"})
}

func (h *Handler) download(w http.ResponseWriter, r *http.Request, fileID string) {
	principal, _ := auth.PrincipalFromContext(r.Context())
	record, ok := h.visibleFile(w, r, principal.WorkspaceUUID, fileID, "File not found: "+fileID, "Could not download file", "get file before download")
	if !ok {
		return
	}
	if !record.Downloadable {
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusBadRequest, "invalid_request_error", "File is not downloadable"))
		return
	}
	h.writeStoredFile(w, r, record, true)
}

func (h *Handler) RegisterConsoleRoutes(router chi.Router) {
	router.Get("/workspaces/{workspaceId}/files/{fileId}", h.consoleFileMetadata)
	router.Get("/workspaces/{workspaceId}/files/{fileId}/content", h.consoleFileContent)
}

func (h *Handler) consoleFileContent(w http.ResponseWriter, r *http.Request) {
	principal, ok := consoleFilePrincipal(r)
	if !ok {
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusNotFound, "not_found_error", "File not found"))
		return
	}
	record, err := h.previewFile(r, principal.WorkspaceUUID, chi.URLParam(r, "fileId"))
	if err != nil {
		h.writePreviewLookupError(w, r, err)
		return
	}
	if _, inlineAllowed := safePreviewContentType(record.MimeType); !inlineAllowed {
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusBadRequest, "invalid_request_error", "File is not previewable"))
		return
	}
	h.writeStoredFile(w, r, record, false)
}

func (h *Handler) consoleFileMetadata(w http.ResponseWriter, r *http.Request) {
	principal, ok := consoleFilePrincipal(r)
	if !ok {
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusNotFound, "not_found_error", "File not found"))
		return
	}
	record, err := h.previewFile(r, principal.WorkspaceUUID, chi.URLParam(r, "fileId"))
	if err != nil {
		h.writePreviewLookupError(w, r, err)
		return
	}
	httpapi.WriteJSON(w, http.StatusOK, map[string]string{"filename": record.Filename})
}

func (h *Handler) previewFile(r *http.Request, workspaceUUID, fileID string) (db.FileRecord, error) {
	record, err := h.db.GetFile(r.Context(), workspaceUUID, fileID)
	if err == nil || !errors.Is(err, db.ErrNotFound) {
		return record, err
	}
	sessionID := strings.TrimSpace(r.URL.Query().Get("session_id"))
	if sessionID == "" {
		return db.FileRecord{}, db.ErrNotFound
	}
	session, ok, err := h.db.GetSession(r.Context(), workspaceUUID, sessionID)
	if err != nil {
		return db.FileRecord{}, err
	}
	if !ok {
		return db.FileRecord{}, db.ErrNotFound
	}
	return h.db.GetSessionAttachmentFile(r.Context(), workspaceUUID, session.UUID, fileID)
}

func (h *Handler) writePreviewLookupError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, db.ErrNotFound) {
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusNotFound, "not_found_error", "File not found"))
		return
	}
	h.logger.ErrorContext(r.Context(), "get file before preview", "error", err)
	httpapi.WriteError(w, r, httpapi.NewError(http.StatusInternalServerError, "api_error", "Could not preview file"))
}

func consoleFilePrincipal(r *http.Request) (auth.Principal, bool) {
	principal, ok := auth.PrincipalFromContext(r.Context())
	if !ok || chi.URLParam(r, "orgUuid") != principal.OrganizationUUID {
		return auth.Principal{}, false
	}
	workspaceID := chi.URLParam(r, "workspaceId")
	if workspaceID == "" || (workspaceID != "default" && workspaceID != principal.WorkspaceUUID && workspaceID != principal.WorkspaceExternalID) {
		return auth.Principal{}, false
	}
	return principal, true
}

func (h *Handler) visibleFile(w http.ResponseWriter, r *http.Request, workspaceUUID, fileID, missingMessage, failureMessage, logEvent string) (db.FileRecord, bool) {
	record, err := h.db.GetFile(r.Context(), workspaceUUID, fileID)
	if err == nil {
		return record, true
	}
	if errors.Is(err, db.ErrNotFound) {
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusNotFound, "not_found_error", missingMessage))
		return db.FileRecord{}, false
	}
	h.logger.ErrorContext(r.Context(), logEvent, "error", err)
	httpapi.WriteError(w, r, httpapi.NewError(http.StatusInternalServerError, "api_error", failureMessage))
	return db.FileRecord{}, false
}

const (
	fileContentSecurityPolicy = "default-src 'none'; sandbox"
	fallbackDownloadMimeType  = "application/octet-stream"
	fallbackDownloadFilename  = "file"
)

func previewableImage(mimeType string) bool {
	switch mimeType {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return true
	default:
		return false
	}
}

func isActiveWebMediaType(mediaType string) bool {
	switch mediaType {
	case "text/html",
		"application/xhtml+xml",
		"image/svg+xml",
		"text/xml",
		"application/xml",
		"text/javascript",
		"application/javascript",
		"application/x-javascript",
		"text/ecmascript",
		"application/ecmascript",
		"application/x-shockwave-flash",
		"text/xsl",
		"application/xslt+xml",
		"multipart/related",
		"message/rfc822",
		"application/x-mimearchive",
		"multipart/x-mixed-replace",
		"text/cache-manifest",
		"text/x-component":
		return true
	default:
		return strings.HasSuffix(mediaType, "+xml") || strings.HasSuffix(mediaType, "+html")
	}
}

func safePreviewContentType(raw string) (string, bool) {
	mediaType, _, err := mime.ParseMediaType(raw)
	if err == nil && previewableImage(mediaType) {
		return mediaType, true
	}
	return fallbackDownloadMimeType, false
}

func safeDownloadContentType(raw string) string {
	mediaType, params, err := mime.ParseMediaType(raw)
	if err != nil || mediaType == "" || isActiveWebMediaType(mediaType) {
		return fallbackDownloadMimeType
	}
	if formatted := mime.FormatMediaType(mediaType, params); formatted != "" {
		return formatted
	}
	return mediaType
}

func sanitizeDispositionFilename(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		if unicode.IsControl(r) || r == utf8.RuneError {
			continue
		}
		if r == '/' || r == '\\' {
			b.WriteByte('_')
			continue
		}
		b.WriteRune(r)
	}
	cleaned := strings.TrimSpace(b.String())
	if cleaned == "" || cleaned == "." || cleaned == ".." {
		return fallbackDownloadFilename
	}
	return cleaned
}

func attachmentContentDisposition(filename string) string {
	formatted := mime.FormatMediaType("attachment", map[string]string{
		"filename": sanitizeDispositionFilename(filename),
	})
	if formatted == "" {
		return "attachment"
	}
	return formatted
}

func writeSafeObjectHeaders(w http.ResponseWriter, rawMIME, filename string, forceAttachment bool) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", fileContentSecurityPolicy)
	if forceAttachment {
		w.Header().Set("Content-Type", safeDownloadContentType(rawMIME))
		w.Header().Set("Content-Disposition", attachmentContentDisposition(filename))
		return
	}
	safeType, inlineAllowed := safePreviewContentType(rawMIME)
	w.Header().Set("Content-Type", safeType)
	if !inlineAllowed {
		w.Header().Set("Content-Disposition", attachmentContentDisposition(filename))
	}
}

func (h *Handler) writeStoredFile(w http.ResponseWriter, r *http.Request, record db.FileRecord, forceAttachment bool) {
	object, err := h.store.Open(r.Context(), record.S3Key, nil)
	if err != nil {
		h.logger.ErrorContext(r.Context(), "get object", "error", err)
		httpapi.WriteError(w, r, httpapi.NewError(http.StatusInternalServerError, "api_error", "Could not download file"))
		return
	}
	defer object.Body.Close()

	writeSafeObjectHeaders(w, record.MimeType, record.Filename, forceAttachment)
	w.Header().Set("Content-Length", strconv.FormatInt(record.SizeBytes, 10))
	w.WriteHeader(http.StatusOK)
	copied, copyErr := io.Copy(w, object.Body)
	if copyErr != nil {
		h.logger.ErrorContext(r.Context(), "download object stream failed", "file_id", record.ExternalID, "key", record.S3Key, "bytes_copied", copied, "expected_size", record.SizeBytes, "error", copyErr)
		return
	}
	if copied != record.SizeBytes {
		h.logger.WarnContext(r.Context(), "download object stream size mismatch", "file_id", record.ExternalID, "key", record.S3Key, "bytes_copied", copied, "expected_size", record.SizeBytes)
	}
}

func (h *Handler) cleanupUploadedObjectAfterMetadataFailure(ctx context.Context, record db.FileRecord) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if err := h.store.Delete(cleanupCtx, record.S3Key, storage.DeleteOptions{}); err != nil {
		h.logger.ErrorContext(ctx, "delete object after metadata failure", "file_id", record.ExternalID, "key", record.S3Key, "error", err)
		if enqueueErr := h.db.EnqueueObjectCleanupJob(cleanupCtx, record.WorkspaceUUID, record.S3Bucket, record.S3Key, record.ExternalID); enqueueErr != nil {
			h.logger.ErrorContext(ctx, "enqueue object cleanup after metadata failure", "file_id", record.ExternalID, "key", record.S3Key, "error", enqueueErr)
		}
	}
}

func validateFilename(filename string) error {
	if filename == "" || len(filename) > 255 {
		return errors.New("Invalid file name")
	}
	for _, r := range filename {
		if r < 32 || strings.ContainsRune(`<>:|?*\/`, r) {
			return errors.New("Invalid file name")
		}
	}
	if !utf8.ValidString(filename) {
		return errors.New("Invalid file name")
	}
	return nil
}

func detectContentType(header *multipart.FileHeader) string {
	if value := header.Header.Get("Content-Type"); value != "" {
		return value
	}
	if ext := filepath.Ext(header.Filename); ext != "" {
		if value := mime.TypeByExtension(ext); value != "" {
			return value
		}
	}
	return "application/octet-stream"
}

func sanitizeForKey(filename string) string {
	var b strings.Builder
	for _, r := range filename {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "file"
	}
	return b.String()
}

func parseLimit(r *http.Request) (int, error) {
	raw := r.URL.Query().Get("limit")
	if raw == "" {
		return 20, nil
	}
	limit, err := strconv.Atoi(raw)
	if err != nil || limit < 1 || limit > 1000 {
		return 0, errors.New("limit must be between 1 and 1000")
	}
	return limit, nil
}

func metadataFromRecord(record db.FileRecord) fileMetadata {
	var scope map[string]any
	if record.ScopeID != nil && *record.ScopeID != "" {
		scopeType := "session"
		if record.ScopeType != nil && *record.ScopeType != "" {
			scopeType = *record.ScopeType
		}
		scope = map[string]any{"id": *record.ScopeID, "type": scopeType}
	}
	return fileMetadata{
		ID:           record.ExternalID,
		Type:         "file",
		Filename:     record.Filename,
		MimeType:     record.MimeType,
		SizeBytes:    record.SizeBytes,
		CreatedAt:    record.CreatedAt.UTC().Format(time.RFC3339),
		Downloadable: record.Downloadable,
		Scope:        scope,
	}
}

func cleanupMultipart(form *multipart.Form) {
	if form != nil {
		_ = form.RemoveAll()
	}
}
