package harnessworker

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
)

func TestHarnessControlPrefixFanoutAndRootTurnMatching(t *testing.T) {
	ctx := t.Context()
	queue := harnessTestQueue(t)
	sessionUUID := uuid.NewString()
	turn1UUID := uuid.NewString()
	turn2UUID := uuid.NewString()
	child1ThreadUUID := uuid.NewString()
	child1TurnUUID := uuid.NewString()
	child2ThreadUUID := uuid.NewString()
	child2TurnUUID := uuid.NewString()

	watch := func(target controlTarget) (context.Context, *controlWatcher) {
		w, err := queue.watchControl(ctx, sessionUUID, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(w.close)
		runCtx, cancel := context.WithCancel(ctx)
		t.Cleanup(cancel)
		if w.bind(target, cancel) {
			t.Fatalf("unexpected pre-cancel for %+v", target)
		}
		return runCtx, w
	}

	root1Ctx, _ := watch(controlTarget{sessionUUID: sessionUUID, threadUUID: sessionUUID, turnUUID: turn1UUID, rootTurnUUID: turn1UUID})
	child1Ctx, _ := watch(controlTarget{sessionUUID: sessionUUID, threadUUID: child1ThreadUUID, turnUUID: child1TurnUUID, rootTurnUUID: turn1UUID})
	root2Ctx, _ := watch(controlTarget{sessionUUID: sessionUUID, threadUUID: sessionUUID, turnUUID: turn2UUID, rootTurnUUID: turn2UUID})
	child2Ctx, _ := watch(controlTarget{sessionUUID: sessionUUID, threadUUID: child2ThreadUUID, turnUUID: child2TurnUUID, rootTurnUUID: turn2UUID})

	if err := queue.PublishControl(ctx, db.HarnessControlSignal{
		Action:      db.HarnessControlActionCancel,
		Reason:      db.HarnessControlReasonUserInterrupt,
		SessionUUID: sessionUUID,
		ThreadUUID:  child1ThreadUUID,
		TurnUUID:    child1TurnUUID,
	}); err != nil {
		t.Fatal(err)
	}
	waitContextCanceled(t, child1Ctx, "child1 single-thread cancel")
	assertContextAlive(t, root1Ctx, "root1 after child1 cancel")
	assertContextAlive(t, root2Ctx, "root2 after child1 cancel")
	assertContextAlive(t, child2Ctx, "child2 after child1 cancel")

	child1AgainCtx, _ := watch(controlTarget{sessionUUID: sessionUUID, threadUUID: child1ThreadUUID, turnUUID: child1TurnUUID, rootTurnUUID: turn1UUID})
	if err := queue.PublishControl(ctx, db.HarnessControlSignal{
		Action:       db.HarnessControlActionCancel,
		Reason:       db.HarnessControlReasonUserInterrupt,
		SessionUUID:  sessionUUID,
		RootTurnUUID: turn1UUID,
	}); err != nil {
		t.Fatal(err)
	}
	waitContextCanceled(t, root1Ctx, "root1 primary interrupt")
	waitContextCanceled(t, child1AgainCtx, "child1 primary interrupt via root_turn_uuid")
	assertContextAlive(t, root2Ctx, "root2 must not be cancelled by turn1 interrupt")
	assertContextAlive(t, child2Ctx, "child2 must not be cancelled by turn1 interrupt")

	if err := queue.PublishControl(ctx, db.HarnessControlSignal{
		Action:      db.HarnessControlActionCancel,
		Reason:      db.HarnessControlReasonSessionTerminated,
		SessionUUID: sessionUUID,
	}); err != nil {
		t.Fatal(err)
	}
	waitContextCanceled(t, root2Ctx, "root2 session terminated")
	waitContextCanceled(t, child2Ctx, "child2 session terminated")
}

func TestHarnessControlSubscribeBeforeClaimBuffersArrival(t *testing.T) {
	ctx := t.Context()
	queue := harnessTestQueue(t)
	sessionUUID := uuid.NewString()
	turnUUID := uuid.NewString()

	watcher, err := queue.watchControl(ctx, sessionUUID, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer watcher.close()

	if err := queue.PublishControl(ctx, db.HarnessControlSignal{
		Action:       db.HarnessControlActionCancel,
		Reason:       db.HarnessControlReasonUserInterrupt,
		SessionUUID:  sessionUUID,
		RootTurnUUID: turnUUID,
	}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for {
		watcher.mu.Lock()
		count := len(watcher.buffered)
		watcher.mu.Unlock()
		if count > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("control message did not arrive in pre-claim buffer")
		}
		time.Sleep(5 * time.Millisecond)
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if !watcher.bind(controlTarget{
		sessionUUID:  sessionUUID,
		threadUUID:   sessionUUID,
		turnUUID:     turnUUID,
		rootTurnUUID: turnUUID,
	}, cancel) {
		t.Fatal("bind did not cancel from buffered pre-claim control message")
	}
	if runCtx.Err() == nil {
		t.Fatal("runCtx was not cancelled immediately on bind")
	}
}

func TestHarnessControlAbortsBlockedModelStream(t *testing.T) {
	ctx := t.Context()
	queue := harnessTestQueue(t)
	sessionUUID := uuid.NewString()
	turnUUID := uuid.NewString()

	modelEntered := make(chan struct{})
	modelDisconnected := make(chan struct{})
	var sawFinish atomic.Bool

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		close(modelEntered)
		<-r.Context().Done()
		close(modelDisconnected)
	})
	mux.HandleFunc("/v1/code/sessions/test/worker/events", func(w http.ResponseWriter, r *http.Request) {
		decoder := json.NewDecoder(r.Body)
		for {
			var frame codesessions.HarnessModelFrame
			if err := decoder.Decode(&frame); err != nil {
				if err != io.EOF {
					return
				}
				break
			}
			if frame.Type == codesessions.HarnessModelFinish {
				sawFinish.Store(true)
			}
		}
		w.WriteHeader(http.StatusNoContent)
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	watcher, err := queue.watchControl(ctx, sessionUUID, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer watcher.close()

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if watcher.bind(controlTarget{
		sessionUUID:  sessionUUID,
		threadUUID:   sessionUUID,
		turnUUID:     turnUUID,
		rootTurnUUID: turnUUID,
	}, cancel) {
		t.Fatal("unexpected early cancel")
	}

	worker := Worker{apiURL: server.URL, queue: queue, logger: slog.New(slog.DiscardHandler)}
	claim := db.HarnessTurnClaim{
		Lease:       db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: turnUUID, SessionUUID: sessionUUID, ThreadUUID: sessionUUID}},
		CodeSession: db.CodeSession{ExternalID: "test", Model: "test", Metadata: json.RawMessage(`{"config":{"system_prompt":"Test."}}`)},
	}
	catalog := llmproviders.NewCatalog([]db.LLMProvider{{Slug: "default", Models: db.LLMModels{{ID: "test"}}}})
	config, err := resolveModelConfig(claim, nil, catalog)
	if err != nil {
		t.Fatal(err)
	}
	user := cloudharness.UserMessage{Text: "stream forever"}
	input := cloudharness.StepInput{Message: cloudharness.InputMessage{GroupID: cloudharness.ThreadID(sessionUUID), Content: user}}

	streamDone := make(chan error, 1)
	go func() {
		streamDone <- worker.runModelStream(runCtx, claim, "test-token", config, nil, []cloudharness.Message{user}, []cloudharness.StepInput{input}, nil)
	}()

	select {
	case <-modelEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("model stream did not start")
	}

	startedAt := time.Now()
	if err := queue.PublishControl(ctx, db.HarnessControlSignal{
		Action:       db.HarnessControlActionCancel,
		Reason:       db.HarnessControlReasonUserInterrupt,
		SessionUUID:  sessionUUID,
		RootTurnUUID: turnUUID,
	}); err != nil {
		t.Fatal(err)
	}

	select {
	case err := <-streamDone:
		if err == nil {
			t.Fatal("expected stream cancellation error")
		}
		if elapsed := time.Since(startedAt); elapsed > time.Second {
			t.Fatalf("model stream took %s to abort after control signal", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("model stream did not abort on control signal")
	}

	select {
	case <-modelDisconnected:
	case <-time.After(time.Second):
		t.Fatal("upstream model request context was not cancelled")
	}
	if sawFinish.Load() {
		t.Fatal("cancelled model stream must not send HarnessModelFinish")
	}
}

func TestHarnessControlValidation(t *testing.T) {
	sessionUUID := uuid.NewString()
	replay := controlEnvelope{
		Version:     controlVersion,
		Action:      db.HarnessControlActionReplay,
		SessionUUID: sessionUUID,
	}
	if err := replay.validate(); err != nil {
		t.Fatalf("reserved replay action rejected: %v", err)
	}
	if matchesControl(replay, controlTarget{sessionUUID: sessionUUID, threadUUID: sessionUUID}) {
		t.Fatal("replay action must not trigger cancel match")
	}
	for _, invalid := range []controlEnvelope{
		{Version: 99, Action: db.HarnessControlActionCancel, SessionUUID: sessionUUID},
		{Version: controlVersion, Action: "pause", SessionUUID: sessionUUID},
		{Version: controlVersion, Action: db.HarnessControlActionCancel, SessionUUID: "not-a-uuid"},
		{Version: controlVersion, Action: db.HarnessControlActionCancel, SessionUUID: sessionUUID, ThreadUUID: "bad"},
	} {
		if err := invalid.validate(); err == nil {
			t.Fatalf("invalid control envelope accepted: %+v", invalid)
		}
	}
}

func waitContextCanceled(t *testing.T, ctx context.Context, label string) {
	t.Helper()
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatalf("%s did not cancel within 1s", label)
	}
}

func assertContextAlive(t *testing.T, ctx context.Context, label string) {
	t.Helper()
	select {
	case <-ctx.Done():
		t.Fatalf("%s was unexpectedly cancelled", label)
	case <-time.After(50 * time.Millisecond):
	}
}
