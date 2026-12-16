package harnessworker

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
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

	worker, starter := newDirectTestWorker(server.URL)
	worker.queue = queue
	worker.logger = slog.New(slog.DiscardHandler)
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
		streamDone <- worker.runModelStream(runCtx, claim, config, nil, []cloudharness.Message{user}, []cloudharness.StepInput{input}, nil)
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
	if slices.ContainsFunc(starter.latestFrames(), func(frame codesessions.HarnessModelFrame) bool {
		return frame.Type == codesessions.HarnessModelFinish
	}) {
		t.Fatal("cancelled model stream must not send HarnessModelFinish")
	}
	if latest := starter.latestSession(); latest == nil || !latest.aborted {
		t.Fatal("cancelled model stream must invoke Abort cleanup")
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

func TestHarnessControlSinglePersistentSubscriptionAndCleanup(t *testing.T) {
	ctx := t.Context()
	server, err := natsserver.NewServer(&natsserver.Options{
		Host: "127.0.0.1", Port: -1, NoSigs: true, JetStream: true, StoreDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		server.Shutdown()
		server.WaitForShutdown()
	})
	go server.Start()
	if !server.ReadyForConnections(5 * time.Second) {
		t.Fatal("JetStream server did not start")
	}

	pubConn, err := nats.Connect(server.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pubConn.Close)
	pubQueue, err := Provision(ctx, pubConn, 1)
	if err != nil {
		t.Fatal(err)
	}
	if pubQueue.controls.sub != nil {
		t.Fatal("publisher queue from Provision must not subscribe to control wildcard")
	}

	workerConn, err := nats.Connect(server.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(workerConn.Close)
	workerQueue, err := Bind(ctx, workerConn)
	if err != nil {
		t.Fatal(err)
	}
	if workerQueue.controls.sub == nil || !workerQueue.controls.sub.IsValid() {
		t.Fatal("worker queue from Bind must initialize persistent control subscription")
	}
	baseSubs := workerConn.NumSubscriptions()

	const sessions = 32
	const watchersPerSession = 4
	var wg sync.WaitGroup
	for range sessions {
		sessionUUID := uuid.NewString()
		for range watchersPerSession {
			wg.Go(func() {
				w, watchErr := workerQueue.watchControl(ctx, sessionUUID, slog.New(slog.DiscardHandler))
				if watchErr != nil {
					t.Errorf("watchControl failed: %v", watchErr)
					return
				}
				if got := workerConn.NumSubscriptions(); got != baseSubs {
					t.Errorf("subscription count changed during watchControl: got %d, want %d", got, baseSubs)
				}
				w.close()
				w.close()
			})
		}
	}
	wg.Wait()

	if got := workerConn.NumSubscriptions(); got != baseSubs {
		t.Fatalf("unexpected subscription count after closing watchers: got %d, want %d", got, baseSubs)
	}
	workerQueue.controls.mu.RLock()
	remaining := len(workerQueue.controls.watchers)
	workerQueue.controls.mu.RUnlock()
	if remaining != 0 {
		t.Fatalf("leaked %d session entries in controlRouter watchers map", remaining)
	}
}

func TestHarnessControlSubjectPrefixFilterIgnoresUnwatchedSessions(t *testing.T) {
	sessionUUID := uuid.NewString()
	threadUUID := uuid.NewString()
	for _, valid := range []struct {
		subject string
		want    string
	}{
		{controlSessionSubject(sessionUUID), sessionUUID},
		{controlThreadSubject(sessionUUID, threadUUID), sessionUUID},
	} {
		got, ok := parseControlSubjectSession(valid.subject)
		if !ok || got != valid.want {
			t.Fatalf("parseControlSubjectSession(%q) = (%q, %v), want (%q, true)", valid.subject, got, ok, valid.want)
		}
	}
	for _, invalid := range []string{
		"",
		"oma.harness.turns.v1.abc.def",
		controlSubjectPrefix,
		controlSubjectPrefix + sessionUUID,
		controlSubjectPrefix + sessionUUID + ".",
		controlSubjectPrefix + ".all",
	} {
		if got, ok := parseControlSubjectSession(invalid); ok {
			t.Fatalf("parseControlSubjectSession(%q) unexpectedly matched %q", invalid, got)
		}
	}

	ctx := t.Context()
	queue := harnessTestQueue(t)
	watchedSession := uuid.NewString()
	unwatchedSession := uuid.NewString()
	turnUUID := uuid.NewString()

	watcher, err := queue.watchControl(ctx, watchedSession, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer watcher.close()
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if watcher.bind(controlTarget{
		sessionUUID:  watchedSession,
		threadUUID:   watchedSession,
		turnUUID:     turnUUID,
		rootTurnUUID: turnUUID,
	}, cancel) {
		t.Fatal("unexpected early cancel")
	}

	if err := queue.conn.Publish(controlSessionSubject(unwatchedSession), []byte("{not-json")); err != nil {
		t.Fatal(err)
	}
	for range 20 {
		if err := queue.PublishControl(ctx, db.HarnessControlSignal{
			Action:      db.HarnessControlActionCancel,
			Reason:      db.HarnessControlReasonSessionTerminated,
			SessionUUID: unwatchedSession,
		}); err != nil {
			t.Fatal(err)
		}
	}
	assertContextAlive(t, runCtx, "watched session after unwatched broadcasts")

	if err := queue.PublishControl(ctx, db.HarnessControlSignal{
		Action:      db.HarnessControlActionCancel,
		Reason:      db.HarnessControlReasonSessionTerminated,
		SessionUUID: watchedSession,
	}); err != nil {
		t.Fatal(err)
	}
	waitContextCanceled(t, runCtx, "watched session cancel")
}

func TestHarnessControlReconnectResyncsAndDisconnectCleansUp(t *testing.T) {
	ctx := t.Context()
	storeDir := t.TempDir()
	startServer := func(port int) (*natsserver.Server, int) {
		srv, err := natsserver.NewServer(&natsserver.Options{
			Host: "127.0.0.1", Port: port, NoSigs: true, JetStream: true, StoreDir: storeDir,
		})
		if err != nil {
			t.Fatal(err)
		}
		go srv.Start()
		if !srv.ReadyForConnections(5 * time.Second) {
			t.Fatal("JetStream server did not start")
		}
		actualPort := srv.Addr().(*net.TCPAddr).Port
		return srv, actualPort
	}

	srv1, port := startServer(-1)
	stopped1 := false
	t.Cleanup(func() {
		if !stopped1 {
			srv1.Shutdown()
			srv1.WaitForShutdown()
		}
	})
	natsURL := (&net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: port}).String()
	clientURL := "nats://" + natsURL

	pubConn, err := nats.Connect(clientURL, nats.ReconnectWait(20*time.Millisecond), nats.MaxReconnects(-1))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pubConn.Close)
	pubQueue, err := Provision(ctx, pubConn, 1)
	if err != nil {
		t.Fatal(err)
	}

	disconnected := make(chan struct{}, 4)
	reconnected := make(chan struct{}, 4)
	workerConn, err := nats.Connect(
		clientURL,
		nats.ReconnectWait(20*time.Millisecond),
		nats.MaxReconnects(-1),
		nats.ReconnectBufSize(-1),
		nats.DisconnectErrHandler(func(*nats.Conn, error) {
			select {
			case disconnected <- struct{}{}:
			default:
			}
		}),
		nats.ReconnectHandler(func(*nats.Conn) {
			select {
			case reconnected <- struct{}{}:
			default:
			}
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(workerConn.Close)
	workerQueue, err := Bind(ctx, workerConn)
	if err != nil {
		t.Fatal(err)
	}
	if got := workerQueue.controls.syncedGen.Load(); got != 1 {
		t.Fatalf("initial syncedGen = %d, want 1", got)
	}

	stopped1 = true
	srv1.Shutdown()
	srv1.WaitForShutdown()

	select {
	case <-disconnected:
	case <-time.After(5 * time.Second):
		t.Fatal("worker connection did not observe disconnect after NATS shutdown")
	}

	disconnectedSession := uuid.NewString()
	failCtx, failCancel := context.WithTimeout(ctx, 150*time.Millisecond)
	_, disconnErr := workerQueue.watchControl(failCtx, disconnectedSession, slog.New(slog.DiscardHandler))
	failCancel()
	if disconnErr == nil {
		t.Fatal("expected watchControl error while NATS server is down")
	}
	workerQueue.controls.mu.RLock()
	leakedDuringOutage := len(workerQueue.controls.watchers)
	workerQueue.controls.mu.RUnlock()
	if leakedDuringOutage != 0 {
		t.Fatalf("leaked %d watchers after failed watchControl during disconnect", leakedDuringOutage)
	}

	srv2, _ := startServer(port)
	t.Cleanup(func() {
		srv2.Shutdown()
		srv2.WaitForShutdown()
	})

	select {
	case <-reconnected:
	case <-time.After(5 * time.Second):
		t.Fatal("worker connection did not reconnect after NATS restart")
	}
	deadline := time.Now().Add(5 * time.Second)
	for pubConn.Status() != nats.CONNECTED && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if pubConn.Status() != nats.CONNECTED {
		t.Fatal("publisher connection did not reconnect")
	}

	sessionUUID := uuid.NewString()
	turnUUID := uuid.NewString()
	watcher, err := workerQueue.watchControl(ctx, sessionUUID, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("watchControl after reconnect failed: %v", err)
	}
	defer watcher.close()

	wantGen := workerConn.Stats().Reconnects + 1
	if got := workerQueue.controls.syncedGen.Load(); got != wantGen || wantGen < 2 {
		t.Fatalf("post-reconnect syncedGen = %d, want %d (>= 2)", got, wantGen)
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if watcher.bind(controlTarget{
		sessionUUID:  sessionUUID,
		threadUUID:   sessionUUID,
		turnUUID:     turnUUID,
		rootTurnUUID: turnUUID,
	}, cancel) {
		t.Fatal("unexpected early cancel after reconnect")
	}
	if err := pubQueue.PublishControl(ctx, db.HarnessControlSignal{
		Action:       db.HarnessControlActionCancel,
		Reason:       db.HarnessControlReasonUserInterrupt,
		SessionUUID:  sessionUUID,
		RootTurnUUID: turnUUID,
	}); err != nil {
		t.Fatalf("PublishControl after reconnect failed: %v", err)
	}
	waitContextCanceled(t, runCtx, "cancel delivery after NATS reconnect")
}

func TestRequestCancelCapturesStreamedPreviewAndStopsLateDeltas(t *testing.T) {
	ctx := t.Context()
	server, err := natsserver.NewServer(&natsserver.Options{
		Host: "127.0.0.1", Port: -1, NoSigs: true, JetStream: true, StoreDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		server.Shutdown()
		server.WaitForShutdown()
	})
	go server.Start()
	if !server.ReadyForConnections(5 * time.Second) {
		t.Fatal("JetStream server did not start")
	}
	conn, err := nats.Connect(server.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(conn.Close)
	if _, err := Provision(ctx, conn, 1); err != nil {
		t.Fatal(err)
	}
	workerQueue, err := Bind(ctx, conn)
	if err != nil {
		t.Fatal(err)
	}
	pubQueue, err := Bind(ctx, conn)
	if err != nil {
		t.Fatal(err)
	}

	sessionUUID := uuid.NewString()
	turnUUID := uuid.NewString()
	watcher, err := workerQueue.watchControl(ctx, sessionUUID, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("watchControl failed: %v", err)
	}
	defer watcher.close()

	stream := &workerModelStream{}
	if err := stream.observe(codesessions.HarnessThinkingStart, "0", "think "); err != nil {
		t.Fatalf("observe thinking start: %v", err)
	}
	if err := stream.observeReasoningDelta("0", "step 1"); err != nil {
		t.Fatalf("observe thinking delta: %v", err)
	}
	if err := stream.observe(codesessions.HarnessTextDelta, "1", "PREFIX-1\n"); err != nil {
		t.Fatalf("observe delta 1: %v", err)
	}
	if err := stream.observe(codesessions.HarnessTextDelta, "1", "LINE-0001\n"); err != nil {
		t.Fatalf("observe delta 2: %v", err)
	}
	watcher.setCapture(stream.interruptedPreview)

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if watcher.bind(controlTarget{
		sessionUUID:  sessionUUID,
		threadUUID:   sessionUUID,
		turnUUID:     turnUUID,
		rootTurnUUID: turnUUID,
		workerEpoch:  7,
	}, cancel) {
		t.Fatal("unexpected early cancel")
	}

	preview, err := pubQueue.RequestCancel(ctx, db.HarnessControlSignal{
		Action:      db.HarnessControlActionCancel,
		Reason:      db.HarnessControlReasonUserInterrupt,
		SessionUUID: sessionUUID,
		ThreadUUID:  sessionUUID,
	})
	if err != nil {
		t.Fatalf("RequestCancel failed: %v", err)
	}
	if preview == nil {
		t.Fatal("expected non-nil interrupted preview")
	}
	if preview.TurnUUID != turnUUID || preview.ThreadUUID != sessionUUID || preview.WorkerEpoch != 7 {
		t.Fatalf("unexpected preview scope: %+v", preview)
	}
	if preview.Text != "PREFIX-1\nLINE-0001\n" {
		t.Fatalf("preview.Text = %q, want %q", preview.Text, "PREFIX-1\nLINE-0001\n")
	}
	if len(preview.Blocks) != 2 ||
		preview.Blocks[0].Index != 0 || preview.Blocks[0].Type != "reasoning" || preview.Blocks[0].Text != "think step 1" ||
		preview.Blocks[1].Index != 1 || preview.Blocks[1].Type != "text" || preview.Blocks[1].Text != "PREFIX-1\nLINE-0001\n" {
		t.Fatalf("preview.Blocks = %+v", preview.Blocks)
	}
	waitContextCanceled(t, runCtx, "RequestCancel should cancel runCtx")
	if !watcher.cancelled() {
		t.Fatal("expected watcher.cancelled() to be true after RequestCancel")
	}
	if err := stream.observe(codesessions.HarnessTextDelta, "1", "LATE-DELTA"); !errors.Is(err, context.Canceled) {
		t.Fatalf("late delta after capture err = %v, want context.Canceled", err)
	}
	if err := stream.observeReasoningDelta("0", "LATE-THINKING"); !errors.Is(err, context.Canceled) {
		t.Fatalf("late thinking delta after capture err = %v, want context.Canceled", err)
	}
}

func BenchmarkWatchControlSteadyState(b *testing.B) {
	ctx := b.Context()
	server, err := natsserver.NewServer(&natsserver.Options{
		Host: "127.0.0.1", Port: -1, NoSigs: true, JetStream: true, StoreDir: b.TempDir(),
	})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		server.Shutdown()
		server.WaitForShutdown()
	})
	go server.Start()
	if !server.ReadyForConnections(5 * time.Second) {
		b.Fatal("JetStream server did not start")
	}
	conn, err := nats.Connect(server.ClientURL())
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(conn.Close)
	if _, err := Provision(ctx, conn, 1); err != nil {
		b.Fatal(err)
	}
	queue, err := Bind(ctx, conn)
	if err != nil {
		b.Fatal(err)
	}
	sessionUUID := uuid.NewString()
	logger := slog.New(slog.DiscardHandler)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		w, watchErr := queue.watchControl(ctx, sessionUUID, logger)
		if watchErr != nil {
			b.Fatal(watchErr)
		}
		w.close()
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
