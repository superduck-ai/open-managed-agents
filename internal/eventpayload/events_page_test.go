package eventpayload

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/storage"
)

type concurrentBlobStore struct {
	storage.ObjectStore
	name      string
	bodies    map[string][]byte
	delay     time.Duration
	inFlight  atomic.Int32
	maxFlight atomic.Int32
	openCalls atomic.Int32
	failOnKey string
	failOnErr error
}

func (s *concurrentBlobStore) Name() string {
	return s.name
}

func (s *concurrentBlobStore) Open(ctx context.Context, key string, _ *storage.ByteRange) (storage.Object, error) {
	s.openCalls.Add(1)
	current := s.inFlight.Add(1)
	for {
		prev := s.maxFlight.Load()
		if current <= prev || s.maxFlight.CompareAndSwap(prev, current) {
			break
		}
	}
	defer s.inFlight.Add(-1)
	if s.failOnKey != "" && key == s.failOnKey {
		return storage.Object{}, s.failOnErr
	}
	if s.delay > 0 {
		select {
		case <-time.After(s.delay):
		case <-ctx.Done():
			return storage.Object{}, ctx.Err()
		}
	}
	body, ok := s.bodies[key]
	if !ok {
		return storage.Object{}, errors.New("missing object")
	}
	return storage.Object{Body: io.NopCloser(bytes.NewReader(body)), Size: int64(len(body))}, nil
}

func TestRestorePublicPageHydratesBlobsConcurrentlyInOrder(t *testing.T) {
	const (
		totalBlobs = 16
		bucket     = "event-bucket"
		ws         = "ws-1"
	)
	bodies := make(map[string][]byte, totalBlobs)
	blobs := make(map[string]db.EventPayloadBlob, totalBlobs)
	events := make([]db.SessionEvent, 0, totalBlobs+2)

	for i := 0; i < totalBlobs; i++ {
		blobUUID := fmt.Sprintf("blob-%02d", i)
		key := fmt.Sprintf("event-payload/%s.json", blobUUID)
		body := []byte(fmt.Sprintf(`{"type":"agent.tool_result","index":%d,"_echo_key":"k"," _echo_source":"proxy"}`, i))
		digest := sha256.Sum256(body)
		bodies[key] = body
		blobs[blobUUID] = db.EventPayloadBlob{
			UUID:          blobUUID,
			WorkspaceUUID: ws,
			Bucket:        bucket,
			Key:           key,
			Size:          int64(len(body)),
			SHA256:        hex.EncodeToString(digest[:]),
		}
		ref := blobUUID
		inline := []byte(`{"type":"agent.tool_result","_trace_context":{"traceparent":"00-11111111111111111111111111111111-2222222222222222-01"}}`)
		events = append(events, db.SessionEvent{
			ExternalID:      fmt.Sprintf("sevt_%02d", i),
			WorkspaceUUID:   ws,
			Payload:         inline,
			PayloadBlobUUID: &ref,
		})
	}
	dupRef := "blob-00"
	events = append(events,
		db.SessionEvent{ExternalID: "sevt_inline", WorkspaceUUID: ws, Payload: []byte(`{"type":"user.message","text":"hi"}`)},
		db.SessionEvent{ExternalID: "sevt_dup", WorkspaceUUID: ws, Payload: []byte(`{}`), PayloadBlobUUID: &dupRef},
	)

	objStore := &concurrentBlobStore{name: bucket, bodies: bodies, delay: 10 * time.Millisecond}
	store := New(nil, objStore)
	var batchCalls atomic.Int32
	restored, err := store.restorePublicPageWithLoader(context.Background(), events, func(_ context.Context, workspaceUUID string, blobUUIDs []string) (map[string]db.EventPayloadBlob, error) {
		batchCalls.Add(1)
		if workspaceUUID != ws || len(blobUUIDs) != totalBlobs {
			return nil, fmt.Errorf("unexpected batch request ws=%s count=%d", workspaceUUID, len(blobUUIDs))
		}
		return blobs, nil
	})
	if err != nil {
		t.Fatalf("restorePublicPageWithLoader: %v", err)
	}
	if batchCalls.Load() != 1 {
		t.Fatalf("batch calls = %d, want 1", batchCalls.Load())
	}
	if objStore.openCalls.Load() != totalBlobs {
		t.Fatalf("open calls = %d, want %d (deduplicated)", objStore.openCalls.Load(), totalBlobs)
	}
	maxFlight := objStore.maxFlight.Load()
	if maxFlight < 2 || maxFlight > maxBlobHydrationConcurrency {
		t.Fatalf("max in-flight = %d, want in [2, %d]", maxFlight, maxBlobHydrationConcurrency)
	}
	if len(restored) != len(events) {
		t.Fatalf("len(restored) = %d, want %d", len(restored), len(events))
	}
	for i := 0; i < totalBlobs; i++ {
		if restored[i].ExternalID != fmt.Sprintf("sevt_%02d", i) {
			t.Fatalf("row %d external id = %q", i, restored[i].ExternalID)
		}
		if restored[i].TraceParent == nil || *restored[i].TraceParent != "00-11111111111111111111111111111111-2222222222222222-01" {
			t.Fatalf("row %d traceparent not lifted: %v", i, restored[i].TraceParent)
		}
		if bytes.Contains(restored[i].Payload, []byte("_echo_key")) {
			t.Fatalf("row %d echo key not stripped: %s", i, restored[i].Payload)
		}
		wantIndex := []byte(fmt.Sprintf(`"index":%d`, i))
		if !bytes.Contains(restored[i].Payload, wantIndex) {
			t.Fatalf("row %d payload out of order: %s", i, restored[i].Payload)
		}
	}
	if !bytes.Equal(restored[totalBlobs].Payload, []byte(`{"type":"user.message","text":"hi"}`)) {
		t.Fatalf("inline row changed: %s", restored[totalBlobs].Payload)
	}
	if !bytes.Contains(restored[totalBlobs+1].Payload, []byte(`"index":0`)) {
		t.Fatalf("duplicate ref row payload = %s", restored[totalBlobs+1].Payload)
	}
}

func TestRestorePublicPagePropagatesErrorAndMissingBlob(t *testing.T) {
	ref := "blob-missing"
	events := []db.SessionEvent{{ExternalID: "sevt_1", WorkspaceUUID: "ws-1", Payload: []byte(`{}`), PayloadBlobUUID: &ref}}
	objStore := &concurrentBlobStore{name: "bucket", bodies: map[string][]byte{}}
	store := New(nil, objStore)
	if _, err := store.restorePublicPageWithLoader(context.Background(), events, func(context.Context, string, []string) (map[string]db.EventPayloadBlob, error) {
		return map[string]db.EventPayloadBlob{}, nil
	}); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("missing blob err = %v, want db.ErrNotFound", err)
	}
}

func TestRestorePublicPageStopsSchedulingAfterCancellation(t *testing.T) {
	const (
		totalBlobs = 16
		bucket     = "event-bucket"
		ws         = "ws-1"
	)
	sentinelErr := errors.New("early s3 failure")
	bodies := make(map[string][]byte, totalBlobs)
	blobs := make(map[string]db.EventPayloadBlob, totalBlobs)
	events := make([]db.SessionEvent, 0, totalBlobs)
	for i := 0; i < totalBlobs; i++ {
		blobUUID := fmt.Sprintf("blob-%02d", i)
		key := fmt.Sprintf("event-payload/%s.json", blobUUID)
		body := []byte(fmt.Sprintf(`{"type":"agent.tool_result","index":%d}`, i))
		digest := sha256.Sum256(body)
		bodies[key] = body
		blobs[blobUUID] = db.EventPayloadBlob{
			UUID:          blobUUID,
			WorkspaceUUID: ws,
			Bucket:        bucket,
			Key:           key,
			Size:          int64(len(body)),
			SHA256:        hex.EncodeToString(digest[:]),
		}
		ref := blobUUID
		events = append(events, db.SessionEvent{
			ExternalID:      fmt.Sprintf("sevt_%02d", i),
			WorkspaceUUID:   ws,
			Payload:         []byte(`{}`),
			PayloadBlobUUID: &ref,
		})
	}
	objStore := &concurrentBlobStore{
		name:      bucket,
		bodies:    bodies,
		delay:     50 * time.Millisecond,
		failOnKey: "event-payload/blob-00.json",
		failOnErr: sentinelErr,
	}
	store := New(nil, objStore)
	_, err := store.restorePublicPageWithLoader(context.Background(), events, func(context.Context, string, []string) (map[string]db.EventPayloadBlob, error) {
		return blobs, nil
	})
	if !errors.Is(err, sentinelErr) {
		t.Fatalf("err = %v, want %v", err, sentinelErr)
	}
	if opened := objStore.openCalls.Load(); opened >= totalBlobs {
		t.Fatalf("openCalls = %d, expected early cancellation to prevent opening all %d keys", opened, totalBlobs)
	}
}

func TestRestorePublicPageReturnsContextErrWhenCanceledAfterMetadataLoad(t *testing.T) {
	const (
		bucket = "event-bucket"
		ws     = "ws-1"
	)
	blobUUID := "blob-cancel"
	key := "event-payload/blob-cancel.json"
	body := []byte(`{"type":"agent.tool_result","ok":true}`)
	digest := sha256.Sum256(body)
	blobs := map[string]db.EventPayloadBlob{
		blobUUID: {
			UUID:          blobUUID,
			WorkspaceUUID: ws,
			Bucket:        bucket,
			Key:           key,
			Size:          int64(len(body)),
			SHA256:        hex.EncodeToString(digest[:]),
		},
	}
	ref := blobUUID
	events := []db.SessionEvent{{
		ExternalID:      "sevt_cancel",
		WorkspaceUUID:   ws,
		Payload:         []byte(`{}`),
		PayloadBlobUUID: &ref,
	}}
	objStore := &concurrentBlobStore{
		name:   bucket,
		bodies: map[string][]byte{key: body},
	}
	store := New(nil, objStore)
	ctx, cancel := context.WithCancel(context.Background())
	restored, err := store.restorePublicPageWithLoader(ctx, events, func(context.Context, string, []string) (map[string]db.EventPayloadBlob, error) {
		cancel()
		return blobs, nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled (restored=%v)", err, restored)
	}
	if opened := objStore.openCalls.Load(); opened != 0 {
		t.Fatalf("openCalls = %d, want 0 after parent cancellation", opened)
	}
}
