package files

import (
	"bytes"
	"io"
	"mime/multipart"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestPreviewableImage(t *testing.T) {
	for _, mime := range []string{"image/png", "image/jpeg", "image/gif", "image/webp"} {
		if !previewableImage(mime) {
			t.Fatalf("previewableImage(%q) = false", mime)
		}
	}
	for _, mime := range []string{"", "text/plain", "application/pdf", "image/svg+xml"} {
		if previewableImage(mime) {
			t.Fatalf("previewableImage(%q) = true", mime)
		}
	}
}

func TestValidateFilename(t *testing.T) {
	for _, filename := range []string{"", strings.Repeat("n", 256), "line\nbreak.txt", "null\x00.txt", "invalid\xff.txt", "a<b", "a>b", "a:b", "a|b", "a?b", "a*b", "a\\b", "a/b"} {
		t.Run("reject "+filename, func(t *testing.T) {
			if err := validateFilename(filename); err == nil {
				t.Fatalf("validateFilename(%q) accepted invalid filename", filename)
			}
		})
	}
	for _, filename := range []string{`quote"name.txt`, "percent%25.txt", "中文 文件🙂.txt", strings.Repeat("n", 255)} {
		t.Run("accept "+filename, func(t *testing.T) {
			if err := validateFilename(filename); err != nil {
				t.Fatalf("validateFilename(%q): %v", filename, err)
			}
		})
	}
}

func TestMultipartQuotedFilename(t *testing.T) {
	const filename = `quote"name.txt`
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(part, "quoted filename content"); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	form, err := multipart.NewReader(&body, writer.Boundary()).ReadForm(1024)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := form.RemoveAll(); err != nil {
			t.Error(err)
		}
	})
	parsed := form.File["file"][0].Filename
	if parsed != filename {
		t.Fatalf("parsed filename = %q, want %q", parsed, filename)
	}
	if err := validateFilename(parsed); err != nil {
		t.Fatalf("multipart filename rejected: %v", err)
	}
	if key := sanitizeForKey(parsed); key != "quote_name.txt" {
		t.Fatalf("object key filename = %q, want quote_name.txt", key)
	}
}

func TestMetadataFromRecordUsesRFC3339Nano(t *testing.T) {
	createdAt := time.Date(2027, time.January, 2, 3, 4, 5, 678912345, time.FixedZone("CST", 8*3600))
	scopeType := "session"
	scopeID := "sesn_test"
	metadata := metadataFromRecord(db.FileRecord{
		ExternalID:   "file_nano",
		Filename:     "report.html",
		MimeType:     "text/html",
		SizeBytes:    3016,
		CreatedAt:    createdAt,
		Downloadable: true,
		ScopeType:    &scopeType,
		ScopeID:      &scopeID,
	})
	want := createdAt.UTC().Format(time.RFC3339Nano)
	if metadata.CreatedAt != want {
		t.Fatalf("created_at = %q, want %q", metadata.CreatedAt, want)
	}
	parsed, err := time.Parse(time.RFC3339Nano, metadata.CreatedAt)
	if err != nil {
		t.Fatalf("parse created_at %q: %v", metadata.CreatedAt, err)
	}
	if !parsed.Equal(createdAt) {
		t.Fatalf("parsed created_at = %v, want %v", parsed, createdAt)
	}
}
