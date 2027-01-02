package files

import (
	"context"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/storage"
)

type stubObjectStore struct {
	storage.ObjectStore
	object storage.Object
}

func (s stubObjectStore) Open(context.Context, string, *storage.ByteRange) (storage.Object, error) {
	return s.object, nil
}

func TestStreamPlatformObjectSecurityHeadersFailClosed(t *testing.T) {
	t.Parallel()

	handler := &Handler{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	for _, tc := range []struct {
		name, contentType, body, wantContentType string
		wantAttachment                           bool
	}{
		{"html downgraded", "TEXT/HTML; charset=utf-8", "<script>fetch('/api/bootstrap')</script>", "application/octet-stream", true},
		{"svg downgraded", "Image/SVG+XML", "<svg xmlns='http://www.w3.org/2000/svg' onload='alert(1)'/>", "application/octet-stream", true},
		{"xhtml downgraded", "application/xhtml+xml", "<html xmlns='http://www.w3.org/1999/xhtml'/>", "application/octet-stream", true},
		{"mhtml downgraded", "multipart/related", "MIME-Version: 1.0", "application/octet-stream", true},
		{"malformed mime downgraded", "not a mime;;;", "payload", "application/octet-stream", true},
		{"safe png with params inline", "IMAGE/PNG; charset=binary", "pngbytes", "image/png", false},
		{"safe webp inline", "image/webp", "webpbytes", "image/webp", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			rec := httptest.NewRecorder()
			object := storage.Object{Body: io.NopCloser(strings.NewReader(tc.body)), Size: int64(len(tc.body)), ContentType: tc.contentType}
			handler.streamPlatformObject(context.Background(), rec, "file-uuid", "workspaces/ws/files/file-uuid/payload.html", "payload.html", "preview", object, tc.contentType)

			if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
				t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
			}
			if got := rec.Header().Get("Content-Security-Policy"); got != fileContentSecurityPolicy {
				t.Fatalf("Content-Security-Policy = %q, want %q", got, fileContentSecurityPolicy)
			}
			if got := rec.Header().Get("Content-Type"); got != tc.wantContentType {
				t.Fatalf("Content-Type = %q, want %q", got, tc.wantContentType)
			}
			disposition := rec.Header().Get("Content-Disposition")
			if tc.wantAttachment {
				mediaType, params, err := mime.ParseMediaType(disposition)
				if err != nil || mediaType != "attachment" || params["filename"] == "" {
					t.Fatalf("Content-Disposition = %q (err=%v), want attachment with filename", disposition, err)
				}
			} else if strings.HasPrefix(strings.ToLower(disposition), "attachment") {
				t.Fatalf("Content-Disposition = %q, want non-attachment", disposition)
			}
		})
	}
}

func TestWriteStoredFileSecurityHeadersFailClosed(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, filename, mimeType, body, wantContentType, wantFilename string
	}{
		{"html forced attachment", "xss.html", "TEXT/HTML; charset=utf-8", "<script>alert(1)</script>", "application/octet-stream", "xss.html"},
		{"svg forced attachment", "vector.svg", "image/svg+xml", "<svg onload='alert(1)'/>", "application/octet-stream", "vector.svg"},
		{"mhtml forced attachment", "page.mht", "message/rfc822", "From: a@b", "application/octet-stream", "page.mht"},
		{"crlf and slash sanitized", "evil\r\nX-Injected: 1/a\\b\u0085.txt", "text/plain", "ok", "text/plain", "evilX-Injected: 1_a_b.txt"},
		{"dot filename fallback", "..", "application/octet-stream", "bin", "application/octet-stream", "file"},
		{"unicode and quotes rfc5987", "报告 \"test\".txt", "text/plain", "plain", "text/plain", "报告 \"test\".txt"},
		{"legitimate json preserved", "data.json", "application/json", `{"ok":true}`, "application/json", "data.json"},
		{"legitimate pdf preserved", "doc.pdf", "application/pdf", "%PDF-1.7", "application/pdf", "doc.pdf"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			handler := &Handler{
				store:  stubObjectStore{object: storage.Object{Body: io.NopCloser(strings.NewReader(tc.body)), Size: int64(len(tc.body))}},
				logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
			}
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/v1/files/file_123/content", nil)
			handler.writeStoredFile(rec, req, db.FileRecord{
				ExternalID: "file_123",
				Filename:   tc.filename,
				MimeType:   tc.mimeType,
				SizeBytes:  int64(len(tc.body)),
				S3Key:      "workspaces/ws/files/f/obj",
			}, true)

			if rec.Code != http.StatusOK || rec.Body.String() != tc.body {
				t.Fatalf("status=%d body=%q, want 200 %q", rec.Code, rec.Body.String(), tc.body)
			}
			if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
				t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
			}
			if got := rec.Header().Get("Content-Security-Policy"); got != fileContentSecurityPolicy {
				t.Fatalf("Content-Security-Policy = %q, want %q", got, fileContentSecurityPolicy)
			}
			if got := rec.Header().Get("Content-Type"); got != tc.wantContentType {
				t.Fatalf("Content-Type = %q, want %q", got, tc.wantContentType)
			}
			disposition := rec.Header().Get("Content-Disposition")
			if strings.ContainsAny(disposition, "\r\n") {
				t.Fatalf("Content-Disposition contains CRLF: %q", disposition)
			}
			mediaType, params, err := mime.ParseMediaType(disposition)
			if err != nil || mediaType != "attachment" || params["filename"] != tc.wantFilename {
				t.Fatalf("Content-Disposition = %q (parsed=%q, %v, err=%v), want attachment filename=%q", disposition, mediaType, params, err, tc.wantFilename)
			}
		})
	}
}
