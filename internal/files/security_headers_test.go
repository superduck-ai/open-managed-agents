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
	object storage.Object
}

func (s stubObjectStore) Ensure(context.Context) error {
	return nil
}

func (s stubObjectStore) Name() string {
	return "test-bucket"
}

func (s stubObjectStore) Upload(context.Context, string, io.Reader, storage.UploadOptions) (storage.UploadResult, error) {
	return storage.UploadResult{}, nil
}

func (s stubObjectStore) Open(context.Context, string, *storage.ByteRange) (storage.Object, error) {
	return s.object, nil
}

func (s stubObjectStore) Copy(context.Context, string, string) (storage.CopyResult, error) {
	return storage.CopyResult{}, nil
}

func (s stubObjectStore) Delete(context.Context, string, storage.DeleteOptions) error {
	return nil
}

func TestStreamPlatformObjectSecurityHeadersFailClosed(t *testing.T) {
	t.Parallel()

	handler := &Handler{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}

	for _, tc := range []struct {
		name            string
		contentType     string
		body            string
		wantContentType string
		wantAttachment  bool
	}{
		{
			name:            "html downgraded to attachment octet-stream",
			contentType:     "text/html; charset=utf-8",
			body:            "<script>fetch('/api/bootstrap')</script>",
			wantContentType: "application/octet-stream",
			wantAttachment:  true,
		},
		{
			name:            "svg downgraded to attachment octet-stream",
			contentType:     "image/svg+xml",
			body:            "<svg xmlns='http://www.w3.org/2000/svg' onload='alert(1)'/>",
			wantContentType: "application/octet-stream",
			wantAttachment:  true,
		},
		{
			name:            "xhtml downgraded to attachment octet-stream",
			contentType:     "application/xhtml+xml",
			body:            "<html xmlns='http://www.w3.org/1999/xhtml'/>",
			wantContentType: "application/octet-stream",
			wantAttachment:  true,
		},
		{
			name:            "safe png stays inline with nosniff and sandbox",
			contentType:     "image/png",
			body:            "pngbytes",
			wantContentType: "image/png",
			wantAttachment:  false,
		},
		{
			name:            "safe webp stays inline with nosniff and sandbox",
			contentType:     "image/webp",
			body:            "webpbytes",
			wantContentType: "image/webp",
			wantAttachment:  false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			recorder := httptest.NewRecorder()
			object := storage.Object{
				Body:        io.NopCloser(strings.NewReader(tc.body)),
				Size:        int64(len(tc.body)),
				ContentType: tc.contentType,
			}
			handler.streamPlatformObject(context.Background(), recorder, "file-uuid", "workspaces/ws/files/file-uuid/payload.html", "preview", object, tc.contentType)

			if got := recorder.Header().Get("X-Content-Type-Options"); got != "nosniff" {
				t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
			}
			if got := recorder.Header().Get("Content-Security-Policy"); got != "default-src 'none'; sandbox" {
				t.Fatalf("Content-Security-Policy = %q, want %q", got, "default-src 'none'; sandbox")
			}
			if got := recorder.Header().Get("Content-Type"); got != tc.wantContentType {
				t.Fatalf("Content-Type = %q, want %q", got, tc.wantContentType)
			}
			disposition := recorder.Header().Get("Content-Disposition")
			if tc.wantAttachment {
				mediaType, params, err := mime.ParseMediaType(disposition)
				if err != nil || mediaType != "attachment" || params["filename"] == "" {
					t.Fatalf("Content-Disposition = %q (err=%v), want attachment with filename", disposition, err)
				}
			} else if strings.HasPrefix(strings.ToLower(disposition), "attachment") {
				t.Fatalf("Content-Disposition = %q, want non-attachment for safe raster image", disposition)
			}
		})
	}
}

func TestWriteStoredFileSecurityHeadersFailClosed(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name            string
		filename        string
		mimeType        string
		body            string
		wantContentType string
		wantFilename    string
	}{
		{
			name:            "html download forced to attachment octet-stream",
			filename:        "xss.html",
			mimeType:        "text/html; charset=utf-8",
			body:            "<script>alert(1)</script>",
			wantContentType: "application/octet-stream",
			wantFilename:    "xss.html",
		},
		{
			name:            "svg download forced to attachment octet-stream",
			filename:        "vector.svg",
			mimeType:        "image/svg+xml",
			body:            "<svg onload='alert(1)'/>",
			wantContentType: "application/octet-stream",
			wantFilename:    "vector.svg",
		},
		{
			name:            "unicode filename encoded safely per rfc 5987",
			filename:        "报告 \"test\".txt",
			mimeType:        "text/plain",
			body:            "plain text payload",
			wantContentType: "text/plain",
			wantFilename:    "报告 \"test\".txt",
		},
		{
			name:            "legitimate json download preserves mime type as attachment",
			filename:        "data.json",
			mimeType:        "application/json",
			body:            `{"ok":true}`,
			wantContentType: "application/json",
			wantFilename:    "data.json",
		},
		{
			name:            "legitimate binary download preserves octet-stream as attachment",
			filename:        "output.bin",
			mimeType:        "application/octet-stream",
			body:            "binary",
			wantContentType: "application/octet-stream",
			wantFilename:    "output.bin",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			handler := &Handler{
				store: stubObjectStore{
					object: storage.Object{
						Body: io.NopCloser(strings.NewReader(tc.body)),
						Size: int64(len(tc.body)),
					},
				},
				logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
			}
			recorder := httptest.NewRecorder()
			request := httptest.NewRequest(http.MethodGet, "/v1/files/file_123/content", nil)
			handler.writeStoredFile(recorder, request, db.FileRecord{
				ExternalID: "file_123",
				Filename:   tc.filename,
				MimeType:   tc.mimeType,
				SizeBytes:  int64(len(tc.body)),
				S3Key:      "workspaces/ws/files/f/obj",
			})

			if recorder.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", recorder.Code)
			}
			if recorder.Body.String() != tc.body {
				t.Fatalf("body = %q, want %q", recorder.Body.String(), tc.body)
			}
			if got := recorder.Header().Get("X-Content-Type-Options"); got != "nosniff" {
				t.Fatalf("X-Content-Type-Options = %q, want nosniff", got)
			}
			if got := recorder.Header().Get("Content-Security-Policy"); got != "default-src 'none'; sandbox" {
				t.Fatalf("Content-Security-Policy = %q, want %q", got, "default-src 'none'; sandbox")
			}
			if got := recorder.Header().Get("Content-Type"); got != tc.wantContentType {
				t.Fatalf("Content-Type = %q, want %q", got, tc.wantContentType)
			}
			disposition := recorder.Header().Get("Content-Disposition")
			mediaType, params, err := mime.ParseMediaType(disposition)
			if err != nil || mediaType != "attachment" || params["filename"] != tc.wantFilename {
				t.Fatalf("Content-Disposition = %q (parsed=%q, %v, err=%v), want attachment filename=%q", disposition, mediaType, params, err, tc.wantFilename)
			}
		})
	}
}
