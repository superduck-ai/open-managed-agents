package remote

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/attachment"
)

type memRemoteBackend struct {
	mu      sync.Mutex
	objects map[string]attachment.RemoteObject
	puts    atomic.Int32
	gets    atomic.Int32
}

func (m *memRemoteBackend) PutObject(_ context.Context, scope attachment.Scope, ref attachment.ImageRef, data []byte) (bool, error) {
	m.puts.Add(1)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.objects == nil {
		m.objects = make(map[string]attachment.RemoteObject)
	}
	key := scope.WorkspaceUUID + "/" + scope.SessionUUID + "/" + ref.SHA256
	if _, exists := m.objects[key]; exists {
		return false, nil
	}
	copied := make([]byte, len(data))
	copy(copied, data)
	m.objects[key] = attachment.RemoteObject{
		Data:      copied,
		MediaType: ref.MediaType,
		SizeBytes: int64(len(copied)),
	}
	return true, nil
}

func (m *memRemoteBackend) GetObject(_ context.Context, scope attachment.Scope, digest string) (attachment.RemoteObject, error) {
	m.gets.Add(1)
	m.mu.Lock()
	defer m.mu.Unlock()
	key := scope.WorkspaceUUID + "/" + scope.SessionUUID + "/" + digest
	obj, ok := m.objects[key]
	if !ok {
		return attachment.RemoteObject{}, attachment.ErrNotFound
	}
	return obj, nil
}

func testRemotePNG(t *testing.T, width, height int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			img.SetRGBA(x, y, color.RGBA{R: uint8(x & 0xff), G: uint8(y & 0xff), B: 99, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestRemoteStoreNormalizeSaveReadCacheAndIntegrity(t *testing.T) {
	backend := &memRemoteBackend{}
	store := NewStore(Options{
		Backend: backend,
		Policy: attachment.NormalizationPolicy{
			MaxPixels:    256 * 256,
			MaxDimension: 512,
			MaxBytes:     256 << 10,
		},
		Concurrency:   2,
		CacheMaxBytes: 1 << 20,
	})
	scope := attachment.Scope{OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", SessionUUID: "sess-1"}

	raw := testRemotePNG(t, 640, 480)
	if err := store.ValidateImage(t.Context(), attachment.SaveImageInput{Data: raw, MediaType: "image/png"}); err != nil {
		t.Fatalf("ValidateImage err = %v", err)
	}
	if backend.puts.Load() != 0 {
		t.Fatalf("ValidateImage should not write remote object, puts=%d", backend.puts.Load())
	}

	saved, err := store.SaveImage(t.Context(), scope, attachment.SaveImageInput{Data: raw, MediaType: "image/png"})
	if err != nil {
		t.Fatalf("SaveImage err = %v", err)
	}
	if !saved.Created || saved.Ref.MediaType != "image/jpeg" || saved.Ref.OriginalDimensions == nil {
		t.Fatalf("unexpected saved image: %+v", saved.Ref)
	}

	hit, err := store.ReadImage(t.Context(), scope, saved.Ref.SHA256)
	if err != nil || !bytes.Equal(hit.Data, saved.Data) || backend.gets.Load() != 0 {
		t.Fatalf("expected warm LRU hit with 0 remote gets: err=%v gets=%d", err, backend.gets.Load())
	}

	coldStore := NewStore(Options{Backend: backend, CacheMaxBytes: 1 << 20})
	firstCold, err := coldStore.ReadImage(t.Context(), scope, saved.Ref.SHA256)
	if err != nil || !bytes.Equal(firstCold.Data, saved.Data) || backend.gets.Load() != 1 {
		t.Fatalf("first cold read = (%v, gets=%d)", err, backend.gets.Load())
	}
	secondCold, err := coldStore.ReadImage(t.Context(), scope, saved.Ref.SHA256)
	if err != nil || !bytes.Equal(secondCold.Data, saved.Data) || backend.gets.Load() != 1 {
		t.Fatalf("second cold read should hit LRU: err=%v gets=%d", err, backend.gets.Load())
	}

	if _, err := coldStore.ReadImage(t.Context(), scope, "not-a-sha256"); !errors.Is(err, attachment.ErrInvalidRef) {
		t.Fatalf("invalid digest err = %v, want ErrInvalidRef", err)
	}

	backend.mu.Lock()
	key := scope.WorkspaceUUID + "/" + scope.SessionUUID + "/" + saved.Ref.SHA256
	corrupt := backend.objects[key]
	corrupt.Data = testRemotePNG(t, 16, 16)
	backend.objects[key] = corrupt
	backend.mu.Unlock()

	uncachedStore := NewStore(Options{Backend: backend, CacheMaxBytes: -1})
	if _, err := uncachedStore.ReadImage(t.Context(), scope, saved.Ref.SHA256); !errors.Is(err, attachment.ErrCorrupt) {
		t.Fatalf("corrupt read err = %v, want ErrCorrupt", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	blockedStore := NewStore(Options{Backend: backend, Concurrency: 1})
	blockedStore.sem <- struct{}{}
	if err := blockedStore.ValidateImage(ctx, attachment.SaveImageInput{Data: raw, MediaType: "image/png"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled concurrency wait err = %v, want context.Canceled", err)
	}
	<-blockedStore.sem
}
