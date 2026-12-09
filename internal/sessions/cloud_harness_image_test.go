package sessions

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/color"
	"image/png"
	"io"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/brainattachments"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/messagemedia"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
	"github.com/superduck-ai/open-managed-agents/internal/storage"
)

type sessionTestAttachmentDB struct {
	records map[string]db.BrainImageAttachment
}

func (m *sessionTestAttachmentDB) GetBrainImageAttachment(_ context.Context, workspaceUUID, sessionUUID, digest string) (db.BrainImageAttachment, error) {
	rec, ok := m.records[workspaceUUID+"/"+sessionUUID+"/"+digest]
	if !ok {
		return db.BrainImageAttachment{}, db.ErrNotFound
	}
	return rec, nil
}

func (m *sessionTestAttachmentDB) PutBrainImageAttachment(_ context.Context, input db.BrainImageAttachment, upload func() error) (bool, error) {
	if m.records == nil {
		m.records = make(map[string]db.BrainImageAttachment)
	}
	key := input.WorkspaceUUID + "/" + input.SessionUUID + "/" + input.SHA256
	if _, exists := m.records[key]; exists {
		return false, nil
	}
	if err := upload(); err != nil {
		return false, err
	}
	m.records[key] = input
	return true, nil
}

type sessionTestObjectStore struct {
	bucket string
	blobs  map[string][]byte
}

func (m *sessionTestObjectStore) Ensure(context.Context) error { return nil }
func (m *sessionTestObjectStore) Name() string                 { return m.bucket }
func (m *sessionTestObjectStore) Upload(_ context.Context, key string, body io.Reader, _ storage.UploadOptions) (storage.UploadResult, error) {
	data, err := io.ReadAll(body)
	if err != nil {
		return storage.UploadResult{}, err
	}
	if m.blobs == nil {
		m.blobs = make(map[string][]byte)
	}
	m.blobs[key] = data
	return storage.UploadResult{}, nil
}

func (m *sessionTestObjectStore) Open(_ context.Context, key string, _ *storage.ByteRange) (storage.Object, error) {
	data, ok := m.blobs[key]
	if !ok {
		return storage.Object{}, storage.ErrNotFound
	}
	return storage.Object{Body: io.NopCloser(bytes.NewReader(data)), Size: int64(len(data))}, nil
}

func (m *sessionTestObjectStore) Copy(context.Context, string, string) (storage.CopyResult, error) {
	return storage.CopyResult{}, nil
}

func (m *sessionTestObjectStore) Delete(context.Context, string, storage.DeleteOptions) error {
	return nil
}

func sessionTestPNG(t *testing.T, width, height int) ([]byte, string) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for i := 3; i < len(img.Pix); i += 4 {
		img.Pix[i] = 255
	}
	img.Set(0, 0, color.RGBA{R: 12, G: 34, B: 56, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	raw := buf.Bytes()
	return raw, base64.StdEncoding.EncodeToString(raw)
}

func TestExternalizeHarnessUserAndToolImagesToS3(t *testing.T) {
	attDB := &sessionTestAttachmentDB{}
	objects := &sessionTestObjectStore{bucket: "oma-test"}
	h := &Handler{
		imageAttachments: brainattachments.NewRemoteStore(attDB, objects, sessioncontract.HarnessToolMediaMaxBytes),
	}
	raw, b64 := sessionTestPNG(t, 96, 48)
	ref := db.HarnessTurnRef{
		OrganizationUUID: "org-1",
		WorkspaceUUID:    "ws-1",
		SessionUUID:      "sess-1",
	}

	blocks, err := h.externalizeHarnessUserBlocks(t.Context(), ref, []cloudharness.UserContentBlock{
		{Type: "text", Text: "check screenshot"},
		{Type: messagemedia.BlockImage, SourceType: messagemedia.SourceBase64, MediaType: "image/png", Data: b64},
	})
	if err != nil {
		t.Fatalf("externalizeHarnessUserBlocks err = %v", err)
	}
	imgBlock := blocks[1]
	if imgBlock.Data != "" || imgBlock.AttachmentSHA256 == "" || imgBlock.SizeBytes != int64(len(raw)) || imgBlock.Width != 96 || imgBlock.Height != 48 {
		t.Fatalf("unexpected externalized user image block: %+v", imgBlock)
	}
	key := brainattachments.ObjectKey("ws-1", "sess-1", imgBlock.AttachmentSHA256)
	if !bytes.Equal(objects.blobs[key], raw) {
		t.Fatalf("S3 object %q missing or mismatched", key)
	}

	toolRes, err := h.externalizeHarnessToolResultMedia(t.Context(), db.Session{
		OrganizationUUID: "org-1",
		WorkspaceUUID:    "ws-1",
		UUID:             "sess-1",
	}, sessioncontract.HarnessToolResult{
		Text:  "screenshot",
		Media: []sessioncontract.HarnessToolMedia{{MediaType: "image/png", Data: b64}},
	})
	if err != nil {
		t.Fatalf("externalizeHarnessToolResultMedia err = %v", err)
	}
	media := toolRes.Media[0]
	if media.Data != "" || media.AttachmentSHA256 != imgBlock.AttachmentSHA256 || media.SizeBytes != int64(len(raw)) || media.Width != 96 || media.Height != 48 {
		t.Fatalf("unexpected externalized tool media: %+v", media)
	}

	_, bigB64 := sessionTestPNG(t, 2400, 2400)
	bigRes, err := h.externalizeHarnessToolResultMedia(t.Context(), db.Session{
		OrganizationUUID: "org-1",
		WorkspaceUUID:    "ws-1",
		UUID:             "sess-1",
	}, sessioncontract.HarnessToolResult{
		Text:  "4k screenshot",
		Media: []sessioncontract.HarnessToolMedia{{MediaType: "image/png", Data: bigB64}},
	})
	if err != nil {
		t.Fatalf("oversized tool media err = %v", err)
	}
	bigMedia := bigRes.Media[0]
	if bigMedia.Data != "" || bigMedia.AttachmentSHA256 == "" || bigMedia.MediaType != "image/jpeg" || bigMedia.Width > 2048 || bigMedia.Height > 2048 {
		t.Fatalf("expected oversized opaque PNG to normalize to <=2048 JPEG in S3: %+v", bigMedia)
	}

	fileRaw, _ := sessionTestPNG(t, 2400, 2400)
	fileKey := "files/ws-1/file_ref.png"
	objects.blobs[fileKey] = append([]byte(nil), fileRaw...)
	h.fileObjects = objects
	h.fileLookup = sessionTestFileLookup{
		records: map[string]db.FileRecord{
			"ws-1/file_ref": {
				ExternalID: "file_ref",
				S3Key:      fileKey,
				MimeType:   "image/png",
				SizeBytes:  int64(len(fileRaw)),
			},
		},
	}
	fileBlocks, err := h.externalizeHarnessUserBlocks(t.Context(), ref, []cloudharness.UserContentBlock{
		{Type: messagemedia.BlockImage, SourceType: messagemedia.SourceFile, FileID: "file_ref"},
	})
	if err != nil {
		t.Fatalf("externalize file_id user block err = %v", err)
	}
	fileImg := fileBlocks[0]
	if fileImg.FileID != "file_ref" || fileImg.Data != "" || fileImg.AttachmentSHA256 == "" || fileImg.MediaType != "image/jpeg" || fileImg.Width <= 0 || fileImg.Height <= 0 || fileImg.Width > 2048 {
		t.Fatalf("unexpected externalized file_id image block: %+v", fileImg)
	}
	if !bytes.Equal(objects.blobs[fileKey], fileRaw) {
		t.Fatal("original Files API object must not be mutated during session ingestion")
	}
}

type sessionTestFileLookup struct {
	records map[string]db.FileRecord
}

func (m sessionTestFileLookup) GetFile(_ context.Context, workspaceUUID, externalID string) (db.FileRecord, error) {
	rec, ok := m.records[workspaceUUID+"/"+externalID]
	if !ok {
		return db.FileRecord{}, db.ErrNotFound
	}
	return rec, nil
}
