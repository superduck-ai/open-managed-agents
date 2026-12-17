//go:build integration

package harnessworker

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestHistoryEpochInterruptPostgres(t *testing.T) {
	raw := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if raw == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}
	r := newSoftBudgetReplay(t, raw, false)
	if err := r.seed(); err != nil {
		t.Fatal(err)
	}
	thread := cloudharness.ThreadID(r.ref.SessionUUID)
	old := r.store.HarnessConversation(r.claim.Lease)
	appendText := func(store *db.HarnessConversationStore, text string) {
		t.Helper()
		if err := store.AppendMessages(r.ctx, thread, []cloudharness.MessageWithID{{ID: text, Message: cloudharness.UserMessage{Text: text}}}); err != nil {
			t.Fatal(err)
		}
	}
	appendText(old, "discarded")
	before, err := old.LoadWatermark(r.ctx, thread)
	if err != nil || before.HistoryEpoch == 0 || before.MessageCount != 1 {
		t.Fatalf("initial watermark: %+v %v", before, err)
	}
	cache := NewConversationCache(HistoryCacheOptions{DiskDir: t.TempDir()})
	if _, err := cache.Load(r.ctx, old, r.ref.SessionUUID, thread, db.HarnessThreadWatermark{}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	interrupt := db.SessionEvent{UUID: uuid.NewString(), ExternalID: "sevt_interrupt", CreatedAt: now, ProcessedAt: now, EventType: "user.interrupt", Payload: json.RawMessage(`{"type":"user.interrupt"}`)}
	if _, err := r.store.AppendSessionUserEvents(r.ctx, r.ref.WorkspaceUUID, softSession, []db.SessionEvent{interrupt}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	wm, err := old.LoadWatermark(r.ctx, thread)
	if err != nil || wm.MessageCount != 0 || wm.HistoryEpoch != before.HistoryEpoch+1 {
		t.Fatalf("interrupt did not discard history: %+v %v", wm, err)
	}
	appendText(r.store.HarnessConversation(db.HarnessTurnLease{Ref: r.ref}), "replacement")
	r.ref.UUID = uuid.NewString()
	next := db.SessionEvent{UUID: r.ref.UUID, ExternalID: "sevt_next", EventType: "user.message", CreatedAt: time.Now().UTC(), Payload: json.RawMessage(`{"content":[{"type":"text","text":"next"}]}`)}
	if _, err = r.store.AppendSessionUserEvents(r.ctx, r.ref.WorkspaceUUID, softSession, []db.SessionEvent{next}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	claim, err := r.store.ClaimHarnessTurn(r.ctx, r.ref, db.HarnessTurnDelivery{InputUUID: r.ref.UUID}, uuid.NewString(), time.Now().Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if claim.Watermark.HistoryEpoch != wm.HistoryEpoch || claim.Watermark.MessageCount != 1 {
		t.Fatalf("claim lost history epoch: %+v", claim.Watermark)
	}
	if err := old.AppendMessages(r.ctx, thread, []cloudharness.MessageWithID{{ID: "stale", Message: cloudharness.UserMessage{Text: "late"}}}); !errors.Is(err, db.ErrWorkerEpochMismatch) {
		t.Fatalf("stale worker append: %v", err)
	}
	r.worker.historyCache = cache
	history, err := r.worker.loadThreadHistory(r.ctx, r.store.HarnessConversation(claim.Lease), claim, thread)
	if err != nil || len(history.Messages) != 1 {
		t.Fatalf("stale model history: %+v %v", history.Messages, err)
	}
	assertHistoryRequest(t, claim, history.Messages)
}

func assertHistoryRequest(t *testing.T, claim db.HarnessTurnClaim, history []cloudharness.Message) {
	t.Helper()
	sent := make(chan bool, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body struct {
			Messages json.RawMessage `json:"messages"`
		}
		valid := json.NewDecoder(req.Body).Decode(&body) == nil && bytes.Contains(body.Messages, []byte("replacement")) && !bytes.Contains(body.Messages, []byte("discarded"))
		select {
		case sent <- valid:
		default:
			t.Error("duplicate model request")
		}
		writeTestMessagesSSE(w, "ok")
	}))
	defer upstream.Close()
	worker, _ := newDirectTestWorker(upstream.URL)
	cfg := modelConfig{id: "test", maxOutputTokens: 4096, contextWindow: 128_000}
	run, err := worker.beginDirectCall(claim, cfg, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = worker.executeModelAttempt(t.Context(), claim.Lease.Ref, run, cfg, cloudharness.AssembledPrompt{}, nil, history, &workerModelStream{}); err != nil {
		t.Fatal(err)
	}
	select {
	case valid := <-sent:
		if !valid {
			t.Fatal("model received stale or missing history")
		}
	default:
		t.Fatal("model request missing")
	}
}
