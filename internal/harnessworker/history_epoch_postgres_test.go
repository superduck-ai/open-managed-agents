//go:build integration

package harnessworker

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/eventpayload"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
	"github.com/superduck-ai/open-managed-agents/internal/messagemedia"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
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
	if err != nil || !before.Exists || before.TailSeq != 1 {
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
	if err != nil || wm.TailSeq != 2 {
		t.Fatalf("interrupt did not append turn_discarded: %+v %v", wm, err)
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
	if claim.Watermark.TailSeq != 3 {
		t.Fatalf("claim watermark mismatch: %+v", claim.Watermark)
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

func TestHarnessExternalTurnInterruptPostgres(t *testing.T) {
	raw := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if raw == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}
	large := strings.Repeat("z", eventpayload.Threshold+1)
	for _, tc := range []struct {
		name, payload, want string
		document            bool
	}{
		{"text", `{"type":"user.message","content":[{"type":"text","text":"a\u0000b"}]}`, "a\x00b", false},
		{"large", `{"type":"user.message","content":[{"type":"text","text":"` + large + `"}]}`, large, false},
		{"document", `{"type":"user.message","content":[{"type":"text","text":"a\u0000b"},{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0xLjQK"}}]}`, "a\x00b", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSoftBudgetReplay(t, raw, false)
			if err := r.seedSession(); err != nil {
				t.Fatal(err)
			}
			ctx, ref := r.ctx, r.ref
			if tc.document {
				path := messagemedia.AttachmentPath("sevt_input", 1, "document", "application/pdf")
				_, err := r.pg.Exec(ctx, `WITH ready AS (
 INSERT INTO files(uuid,external_id,workspace_uuid,filename,mime_type,size_bytes,sha256,s3_bucket,s3_key,created_by_api_key_uuid)
 VALUES(gen_random_uuid(),'file_ready',$1,'ready.pdf','application/pdf',9,repeat('a',64),'events','ready',gen_random_uuid()) RETURNING uuid)
 INSERT INTO session_resources(external_id,organization_uuid,workspace_uuid,session_uuid,session_external_id,resource_type,mount_path,path,parent_path,file_uuid,file_ownership)
 SELECT 'sesrsc_ready',$2,$1,$3,$4,'file',$5,$5,'/uploads/message_attachments/sevt_input',uuid,'owned' FROM ready`, ref.WorkspaceUUID, ref.OrganizationUUID, ref.SessionUUID, softSession, path)
				if err != nil {
					t.Fatal(err)
				}
			}
			objects := &countingMemoryObjectStore{bucket: "events"}
			events, err := eventpayload.New(r.store, objects).PreparePublic(ctx, ref.OrganizationUUID, ref.WorkspaceUUID, []db.SessionEvent{{UUID: ref.UUID, ExternalID: "sevt_input", EventType: "user.message", Payload: json.RawMessage(tc.payload), CreatedAt: time.Now().UTC()}})
			if err != nil || events[0].PayloadBlobUUID == nil {
				t.Fatalf("externalize: %v", err)
			}
			if _, err = r.store.AppendSessionUserEvents(ctx, ref.WorkspaceUUID, softSession, events, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			queue := harnessTestQueue(t)
			svc := codesessions.NewHarnessService(r.store, nil).WithWorkerEventState(nil, objects).WithHarnessInputSender(queue.InputSender)
			session := db.Session{UUID: ref.SessionUUID, ExternalID: softSession, OrganizationUUID: ref.OrganizationUUID, WorkspaceUUID: ref.WorkspaceUUID, ExecutionRuntime: sessioncontract.CloudHarnessRuntime}
			if err = svc.QueuePublicSessionEvents(ctx, session, events); err != nil {
				t.Fatal(err)
			}
			delivery, _ := takeTestDeliveryFrom(t, queue.turns, ref.UUID)
			claim, err := r.store.ClaimHarnessTurn(ctx, ref, delivery.claim(true), uuid.NewString(), time.Now().Add(time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			worker := (&Worker{database: r.store, documentService: svc}).WithObjectStore(objects)
			input, err := worker.loadTurnStepInput(ctx, claim, delivery)
			if err != nil {
				t.Fatal(err)
			}
			user, ok := input.Message.Content.(cloudharness.UserMessage)
			if !ok || user.Text != tc.want {
				t.Fatal("input changed")
			}
			if tc.document && (len(user.Blocks) != 2 || user.Blocks[1].Data != "" || user.Blocks[1].AttachmentFileID != "file_ready" || user.Blocks[1].SandboxPath == "") {
				t.Fatal("unprepared document reached worker")
			}
			turn, found, err := r.store.FindHarnessTurn(ctx, ref)
			if err != nil || !found || turn.Message.PayloadBlobUUID == nil || *turn.Message.PayloadBlobUUID != *events[0].PayloadBlobUUID {
				t.Fatalf("lost blob: %v", err)
			}
			now := time.Now().UTC()
			start := db.SessionEvent{UUID: uuid.NewString(), ExternalID: maevents.HarnessModelRequestID(claim.CodeSession.ExternalID, ref.UUID, claim.Lease.Epoch), EventType: "span.model_request_start", CreatedAt: now, ProcessedAt: now, Payload: json.RawMessage(`{"model":"model"}`)}
			if _, err = r.store.RecordHarnessModelEvents(ctx, claim.Lease, claim.CodeSession, db.HarnessModelStart, []db.SessionEvent{start}, nil); err != nil {
				t.Fatal(err)
			}
			interrupt := db.SessionEvent{UUID: uuid.NewString(), ExternalID: "sevt_interrupt", CreatedAt: time.Now().UTC(), EventType: "user.interrupt", Payload: json.RawMessage(`{"type":"user.interrupt"}`), HarnessInterruptedText: &db.HarnessInterruptedPreview{TurnUUID: ref.UUID, ThreadUUID: ref.ThreadUUID, WorkerEpoch: claim.Lease.Epoch, Text: "partial"}}
			changes, err := r.store.AppendSessionUserEvents(ctx, ref.WorkspaceUUID, softSession, []db.SessionEvent{interrupt}, nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if state, err := r.store.HarnessTurnState(ctx, ref); err != nil || state != db.HarnessInterrupted {
				t.Fatalf("interrupt: %s %v", state, err)
			}
			for _, e := range changes.Events {
				if e.EventType == "agent.message" {
					t.Fatal("unexpected public prefix")
				}
			}
			history, _, err := r.store.HarnessConversation(db.HarnessTurnLease{Ref: ref}).LoadHistory(ctx, cloudharness.ThreadID(ref.ThreadUUID))
			if err != nil || len(history) != 0 {
				t.Fatalf("unexpected model history: %d %v", len(history), err)
			}
		})
	}
}
