package brainattachments

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/attachment"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/storage"
)

type memoryAttachmentDB struct {
	records map[string]db.BrainImageAttachment
}

func (m *memoryAttachmentDB) GetBrainImageAttachment(_ context.Context, workspaceUUID, sessionUUID, digest string) (db.BrainImageAttachment, error) {
	rec, ok := m.records[workspaceUUID+"/"+sessionUUID+"/"+digest]
	if !ok {
		return db.BrainImageAttachment{}, db.ErrNotFound
	}
	return rec, nil
}

func (m *memoryAttachmentDB) PutBrainImageAttachment(_ context.Context, input db.BrainImageAttachment, upload func() error) (bool, error) {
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

type memoryObjectStore struct {
	bucket string
	blobs  map[string][]byte
	opens  int
}

func (m *memoryObjectStore) Ensure(context.Context) error { return nil }
func (m *memoryObjectStore) Name() string                 { return m.bucket }
func (m *memoryObjectStore) Upload(_ context.Context, key string, body io.Reader, _ storage.UploadOptions) (storage.UploadResult, error) {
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

func (m *memoryObjectStore) Open(_ context.Context, key string, _ *storage.ByteRange) (storage.Object, error) {
	m.opens++
	data, ok := m.blobs[key]
	if !ok {
		return storage.Object{}, storage.ErrNotFound
	}
	return storage.Object{Body: io.NopCloser(bytes.NewReader(data)), Size: int64(len(data))}, nil
}

func (m *memoryObjectStore) Copy(context.Context, string, string) (storage.CopyResult, error) {
	return storage.CopyResult{}, nil
}

func (m *memoryObjectStore) Delete(context.Context, string, storage.DeleteOptions) error {
	return nil
}

func encodeTestPNG(t *testing.T, width, height int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	img.Set(0, 0, color.RGBA{R: 255, G: 0, B: 0, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestNewRemoteStorePutReadAndCorruptionDetection(t *testing.T) {
	storeDB := &memoryAttachmentDB{}
	objects := &memoryObjectStore{bucket: "oma-test"}
	store := NewRemoteStore(storeDB, objects, 1<<20)
	scope := attachment.Scope{OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", SessionUUID: "sess-1"}
	pngBytes := encodeTestPNG(t, 64, 32)

	first, err := store.SaveImage(t.Context(), scope, attachment.SaveImageInput{Data: pngBytes, MediaType: "image/png"})
	if err != nil {
		t.Fatalf("SaveImage failed: %v", err)
	}
	if !first.Created || first.Ref.MediaType != "image/png" || first.Ref.Bytes != int64(len(pngBytes)) || first.Ref.Width != 64 || first.Ref.Height != 32 {
		t.Fatalf("unexpected StoredImage: %+v", first.Ref)
	}
	second, err := store.SaveImage(t.Context(), scope, attachment.SaveImageInput{Data: pngBytes, MediaType: "image/png"})
	if err != nil || second.Created || second.Ref.SHA256 != first.Ref.SHA256 {
		t.Fatalf("dedup SaveImage = (%+v, %v)", second.Ref, err)
	}

	coldStore := NewRemoteStore(storeDB, objects, 1<<20)
	got, err := coldStore.ReadImage(t.Context(), scope, first.Ref.SHA256)
	if err != nil || got.Ref.MediaType != "image/png" || !bytes.Equal(got.Data, pngBytes) {
		t.Fatalf("ReadImage = (%d bytes, %q, %v)", len(got.Data), got.Ref.MediaType, err)
	}

	objects.blobs[ObjectKey(scope.WorkspaceUUID, scope.SessionUUID, first.Ref.SHA256)] = encodeTestPNG(t, 16, 16)
	corruptStore := NewRemoteStore(storeDB, objects, 1<<20)
	if _, err := corruptStore.ReadImage(t.Context(), scope, first.Ref.SHA256); !errors.Is(err, attachment.ErrCorrupt) {
		t.Fatalf("corrupt ReadImage err = %v, want attachment.ErrCorrupt", err)
	}
}

type memoryFileLookup struct {
	records map[string]db.FileRecord
}

func (m *memoryFileLookup) GetFile(_ context.Context, workspaceUUID, externalID string) (db.FileRecord, error) {
	rec, ok := m.records[workspaceUUID+"/"+externalID]
	if !ok {
		return db.FileRecord{}, db.ErrNotFound
	}
	return rec, nil
}

func encodeOpaqueTestPNG(t *testing.T, width, height int) []byte {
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
	return buf.Bytes()
}

func TestNormalizeFileImagePreservesOriginalAndNormalizesSessionCopy(t *testing.T) {
	storeDB := &memoryAttachmentDB{}
	objects := &memoryObjectStore{bucket: "oma-test", blobs: map[string][]byte{}}
	store := NewRemoteStore(storeDB, objects, 4<<20)
	scope := attachment.Scope{OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", SessionUUID: "sess-1"}

	original := encodeOpaqueTestPNG(t, 2400, 2400)
	fileKey := "files/ws-1/file_4k.png"
	objects.blobs[fileKey] = append([]byte(nil), original...)
	files := &memoryFileLookup{
		records: map[string]db.FileRecord{
			"ws-1/file_4k": {
				ExternalID: "file_4k",
				S3Key:      fileKey,
				MimeType:   "image/png",
				SizeBytes:  int64(len(original)),
			},
			"ws-1/file_huge": {
				ExternalID: "file_huge",
				S3Key:      "files/ws-1/huge.png",
				MimeType:   "image/png",
				SizeBytes:  attachment.DefaultMaxImageBytes + 1,
			},
		},
	}

	got, ok, err := NormalizeFileImage(t.Context(), files, objects, store, scope, "file_4k", "")
	if err != nil || !ok {
		t.Fatalf("NormalizeFileImage = (%+v, ok=%t, err=%v)", got, ok, err)
	}
	if got.AttachmentSHA256 == "" || got.MediaType != "image/jpeg" || got.Width > 2048 || got.Height > 2048 || got.SizeBytes <= 0 {
		t.Fatalf("expected downscaled normalized JPEG copy: %+v", got)
	}
	if !bytes.Equal(objects.blobs[fileKey], original) {
		t.Fatal("original Files API object must remain untouched")
	}
	if _, exists := objects.blobs[ObjectKey("ws-1", "sess-1", got.AttachmentSHA256)]; !exists {
		t.Fatal("normalized session attachment object missing from S3")
	}

	metaOnly, ok, err := NormalizeFileImage(t.Context(), files, nil, nil, scope, "file_4k", "")
	if err != nil || !ok || metaOnly.AttachmentSHA256 != "" || metaOnly.SizeBytes != int64(len(original)) || metaOnly.MediaType != "image/png" {
		t.Fatalf("metadata-only fallback = (%+v, ok=%t, err=%v)", metaOnly, ok, err)
	}

	if missing, ok, err := NormalizeFileImage(t.Context(), files, objects, store, scope, "file_missing", ""); err != nil || ok || missing != (NormalizedFileImage{}) {
		t.Fatalf("missing file = (%+v, ok=%t, err=%v), want (zero, false, nil)", missing, ok, err)
	}

	if _, _, err := NormalizeFileImage(t.Context(), files, objects, store, scope, "file_huge", ""); !errors.Is(err, attachment.ErrImageTooLarge) {
		t.Fatalf("oversized file err = %v, want attachment.ErrImageTooLarge", err)
	}
}
