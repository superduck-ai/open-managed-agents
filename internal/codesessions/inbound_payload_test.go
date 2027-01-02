package codesessions

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/storage"
	"github.com/superduck-ai/open-managed-agents/internal/workerevents"
)

func TestPrepareInboundEventRejectsOversizedPayloadBeforeStorage(t *testing.T) {
	service := &Service{}
	payload := bytes.Repeat([]byte("x"), workerevents.MaxOffloadedPayloadBytes+1)
	if _, err := service.prepareInboundEvent(t.Context(), db.CodeSession{}, payload, "test", ""); !errors.Is(err, errInboundPayloadTooLarge) {
		t.Fatalf("oversized preparation error = %v", err)
	}
}

func TestActivationReplayPreservesReceiveTimeAcrossInputProcessing(t *testing.T) {
	receivedAt := time.Date(2026, time.September, 27, 8, 10, 0, 0, time.UTC)
	processedAt := receivedAt.Add(5 * time.Minute)
	event := db.SessionEvent{
		UUID: "event-uuid", ExternalID: "sevt_queued", EventType: "user.message", CreatedAt: receivedAt,
		Payload: json.RawMessage(`{"type":"user.message","id":"sevt_queued","processed_at":null,"content":[{"type":"text","text":"hello"}]}`),
	}
	service := &Service{}
	codeSession := db.CodeSession{ExternalID: "cse_test"}
	queued, err := service.convertSessionEventToInbound(t.Context(), codeSession, event)
	if err != nil {
		t.Fatal(err)
	}
	event.ProcessedAt = processedAt
	event.Payload = json.RawMessage(`{"type":"user.message","id":"sevt_queued","processed_at":"2026-09-27T08:15:00Z","content":[{"type":"text","text":"hello"}]}`)
	processed, err := service.convertSessionEventToInbound(t.Context(), codeSession, event)
	if err != nil {
		t.Fatal(err)
	}
	if queued.messageID != processed.messageID {
		t.Fatalf("replay changed Worker message ID: %s != %s", queued.messageID, processed.messageID)
	}
	livePayload, err := service.publicWorkerPayload(t.Context(), codeSession, event)
	if err != nil {
		t.Fatal(err)
	}
	livePrepared, err := service.prepareInboundEvent(t.Context(), codeSession, livePayload, "public-session", publicSessionEventStableSeed(event))
	if err != nil {
		t.Fatal(err)
	}
	if livePrepared.messageID != queued.messageID {
		t.Fatalf("live/outbox message ID %s != activation message ID %s", livePrepared.messageID, queued.messageID)
	}
	for _, inbound := range []preparedInboundEvent{queued, processed} {
		var payload struct {
			CreatedAt string `json:"created_at"`
			Timestamp string `json:"timestamp"`
		}
		if err := json.Unmarshal(inbound.envelope.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		want := receivedAt.Format(time.RFC3339Nano)
		if payload.CreatedAt != want || payload.Timestamp != want {
			t.Fatalf("replayed Worker time = %+v, want %s", payload, want)
		}
	}
}

func TestLoadOffloadedPayloadRejectsMissingCorruptAndOversizedObjects(t *testing.T) {
	payload := []byte(`{"type":"user","text":"hydrate me"}`)
	digest := sha256.Sum256(payload)
	reference := &workerevents.PayloadReference{
		Key: "worker-inbound/test.json", Size: int64(len(payload)), SHA256: hex.EncodeToString(digest[:]), CleanupJobID: "job_test",
	}
	tests := []struct {
		name      string
		store     *payloadTestStore
		reference workerevents.PayloadReference
	}{
		{name: "missing", store: &payloadTestStore{openErr: storage.ErrNotFound}, reference: *reference},
		{name: "object size mismatch", store: &payloadTestStore{data: payload, reportedSize: int64(len(payload) + 1)}, reference: *reference},
		{name: "content size mismatch", store: &payloadTestStore{data: payload[:len(payload)-1], reportedSize: -1}, reference: *reference},
		{name: "digest mismatch", store: &payloadTestStore{data: append([]byte(nil), payload...), reportedSize: int64(len(payload))}, reference: workerevents.PayloadReference{
			Key: reference.Key, Size: reference.Size, SHA256: "bad-digest", CleanupJobID: reference.CleanupJobID,
		}},
		{name: "oversized reference", store: &payloadTestStore{}, reference: workerevents.PayloadReference{
			Key: reference.Key, Size: maxIngressBodySize + 1, SHA256: reference.SHA256, CleanupJobID: reference.CleanupJobID,
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			service := &Service{workerEventObjects: test.store}
			envelope := workerevents.EventEnvelope("cse_test", "csev_test", "payload_test", "user", "", nil, time.Time{})
			envelope.PayloadRef = &test.reference
			if _, err := service.loadOffloadedPayload(context.Background(), envelope); err == nil {
				t.Fatal("load corrupt offloaded payload succeeded")
			}
		})
	}
}

func TestLoadOffloadedPayloadRestoresExactPayload(t *testing.T) {
	payload := []byte(`{"type":"user","text":"hydrate me"}`)
	digest := sha256.Sum256(payload)
	service := &Service{workerEventObjects: &payloadTestStore{data: payload, reportedSize: int64(len(payload))}}
	envelope := workerevents.EventEnvelope("cse_test", "csev_test", "payload_test", "user", "", nil, time.Time{})
	envelope.PayloadRef = &workerevents.PayloadReference{
		Key: "worker-inbound/test.json", Size: int64(len(payload)), SHA256: hex.EncodeToString(digest[:]), CleanupJobID: "job_test",
	}
	loaded, err := service.loadOffloadedPayload(context.Background(), envelope)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(loaded.Payload, payload) || loaded.PayloadRef == nil || loaded.PayloadRef.CleanupJobID != "job_test" {
		t.Fatalf("loaded envelope = %#v", loaded)
	}
	if workerevents.LargePayloadThreshold >= (1 << 20) {
		t.Fatal("large payload threshold leaves no room for the reference envelope")
	}
}

type payloadTestStore struct {
	data         []byte
	reportedSize int64
	openErr      error
}

func (s *payloadTestStore) Ensure(context.Context) error { return nil }
func (s *payloadTestStore) Name() string                 { return "payload-test" }
func (s *payloadTestStore) Upload(context.Context, string, io.Reader, storage.UploadOptions) (storage.UploadResult, error) {
	return storage.UploadResult{}, errors.New("unexpected upload")
}
func (s *payloadTestStore) Open(context.Context, string, *storage.ByteRange) (storage.Object, error) {
	if s.openErr != nil {
		return storage.Object{}, s.openErr
	}
	return storage.Object{Body: io.NopCloser(bytes.NewReader(s.data)), Size: s.reportedSize}, nil
}
func (s *payloadTestStore) Copy(context.Context, string, string) (storage.CopyResult, error) {
	return storage.CopyResult{}, errors.New("unexpected copy")
}
func (s *payloadTestStore) Delete(context.Context, string, storage.DeleteOptions) error {
	return errors.New("unexpected delete")
}
