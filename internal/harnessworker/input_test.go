package harnessworker

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func TestHarnessQueueDecodesScopedTextInput(t *testing.T) {
	ref := testDeliveryRef()
	input := textInput{GroupID: cloudharness.ThreadID(ref.ThreadUUID), Text: "  a text message\n"}
	wrongGroup := textInput{GroupID: cloudharness.ThreadID(uuid.NewString()), Text: input.Text}
	for _, test := range []struct {
		name    string
		input   *textInput
		version int
		kind    string
		want    string
	}{
		{name: "mismatched conversation", version: deliveryVersion, kind: userInputKind, input: &wrongGroup},
		{name: "missing text", version: deliveryVersion, kind: userInputKind},
		{name: "unexpected version", version: 99, kind: userInputKind, input: &input},
		{name: "user text", version: deliveryVersion, kind: userInputKind, input: &input, want: input.Text},
	} {
		t.Run(test.name, func(t *testing.T) {
			payload, err := json.Marshal(deliveryEnvelope{Version: test.version, Turn: ref, Kind: test.kind, Input: test.input})
			if err != nil {
				t.Fatal(err)
			}
			envelope, err := decodeDelivery(payload)
			if test.want == "" {
				if err == nil {
					t.Fatal("invalid input accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			step, err := envelope.stepInput(ref.UUID)
			if err != nil || step.DedupID != ref.UUID || step.Message.GroupID != input.GroupID ||
				!reflect.DeepEqual(step.Message.Content, cloudharness.NewUserMessage(test.want, nil)) {
				t.Fatalf("unexpected input: %+v, %v", step, err)
			}
		})
	}
}

func harnessTestQueue(t *testing.T) *Queue {
	t.Helper()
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
	connection, err := nats.Connect(server.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(connection.Close)
	queue, err := Provision(t.Context(), connection, 1)
	if err != nil {
		t.Fatal(err)
	}
	return queue
}

func TestHarnessJetStreamSplitsTurnsAndResumesByThreadSubject(t *testing.T) {
	ctx := t.Context()
	queue := harnessTestQueue(t)
	ref := testDeliveryRef()
	session := db.Session{UUID: ref.SessionUUID, OrganizationUUID: ref.OrganizationUUID, WorkspaceUUID: ref.WorkspaceUUID}
	thread := cloudharness.ThreadID(ref.SessionUUID)
	sender := queue.InputSender(session)

	input := cloudharness.InputMessage{
		GroupID: thread, Content: cloudharness.NewUserMessage("read a file", nil),
		Metadata: json.RawMessage(`{"event":9007199254740993}`),
	}
	if err := sender.SendToInputQueue(ctx, input, ref.UUID); err != nil {
		t.Fatal(err)
	}
	text, subject := takeTestDeliveryFrom(t, queue.turns, ref.UUID)
	wantTurnSubject := turnSubject(ref.SessionUUID, ref.SessionUUID)
	if subject != wantTurnSubject {
		t.Fatalf("turn subject = %q, want %q", subject, wantTurnSubject)
	}
	steps, err := (&Worker{}).modelInputs(ctx, db.HarnessTurnClaim{InputEventUUID: ref.UUID}, text)
	if err != nil || text.Kind != userInputKind || text.Turn.ThreadUUID != ref.SessionUUID || len(steps) != 1 || steps[0].DedupID != ref.UUID ||
		steps[0].Message.GroupID != input.GroupID || !reflect.DeepEqual(steps[0].Message.Content, input.Content) || string(steps[0].Message.Metadata) != string(input.Metadata) {
		t.Fatalf("user delivery kind = %q, steps = %+v, error = %v", text.Kind, steps, err)
	}

	subThread := uuid.NewString()
	subTurnID := uuid.NewString()
	if err := sender.SendToInputQueue(ctx, cloudharness.InputMessage{
		GroupID: cloudharness.ThreadID(subThread), Content: cloudharness.UserMessage{Text: "subagent task"},
	}, subTurnID); err != nil {
		t.Fatalf("child thread turn rejected: %v", err)
	}
	childText, childSubject := takeTestDeliveryFrom(t, queue.turns, subTurnID)
	if childText.Input == nil || !childText.Input.LoadFromDB || childText.Input.Text != "" {
		t.Fatal("child delivery must reference the stored delegation")
	}
	if childSubject != turnSubject(ref.SessionUUID, subThread) || childText.Turn.ThreadUUID != subThread {
		t.Fatalf("child turn subject = %q, thread = %q", childSubject, childText.Turn.ThreadUUID)
	}

	for _, wake := range []struct {
		kind        string
		content     cloudharness.Input
		interactive bool
	}{
		{choiceResponseKind, cloudharness.ChoiceResponse{}, true},
		{toolResultKind, cloudharness.ToolResultReady{}, true},
		{subagentResultKind, cloudharness.SubagentResultReady{}, true},
		{budgetResumedKind, cloudharness.BudgetResumed{}, true},
		{turnRecoveryKind, cloudharness.TurnRecovery{}, false},
	} {
		id := uuid.NewString()
		message := cloudharness.InputMessage{GroupID: thread, Content: wake.content}
		for range 2 {
			if err := sender.SendToInputQueue(ctx, message, id); err != nil {
				t.Fatal(err)
			}
		}
		consumer := queue.resumes
		wantSubject := resumeSubject(ref.SessionUUID, ref.SessionUUID)
		if wake.interactive {
			consumer = queue.continuations
			wantSubject = continuationSubject(ref.SessionUUID, ref.SessionUUID)
		}
		delivery, gotSubject := takeTestDeliveryFrom(t, consumer, wake.kind+":"+id)
		if gotSubject != wantSubject {
			t.Fatalf("resume subject = %q, want %q", gotSubject, wantSubject)
		}
		if delivery.resumeKind() != wake.kind || delivery.Turn.UUID != id || delivery.Input != nil {
			t.Fatalf("wake delivery = %+v", delivery)
		}
	}
	if message, err := queue.fetchOne(ctx, 100*time.Millisecond); err != nil || message != nil {
		t.Fatalf("unexpected extra delivery: message present %t, error %v", message != nil, err)
	}
}

func TestHarnessJetStreamPurgeSessionClearsOnlyTargetSession(t *testing.T) {
	ctx := t.Context()
	queue := harnessTestQueue(t)
	first := testDeliveryRef()
	second := testDeliveryRef()
	firstSender := queue.InputSender(db.Session{UUID: first.SessionUUID, OrganizationUUID: first.OrganizationUUID, WorkspaceUUID: first.WorkspaceUUID})
	secondSender := queue.InputSender(db.Session{UUID: second.SessionUUID, OrganizationUUID: second.OrganizationUUID, WorkspaceUUID: second.WorkspaceUUID})

	if err := firstSender.SendToInputQueue(ctx, cloudharness.InputMessage{
		GroupID: cloudharness.ThreadID(first.SessionUUID), Content: cloudharness.UserMessage{Text: "first"},
	}, first.UUID); err != nil {
		t.Fatal(err)
	}
	if err := firstSender.SendToInputQueue(ctx, cloudharness.InputMessage{
		GroupID: cloudharness.ThreadID(first.SessionUUID), Content: cloudharness.ToolResultReady{},
	}, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	if err := secondSender.SendToInputQueue(ctx, cloudharness.InputMessage{
		GroupID: cloudharness.ThreadID(second.SessionUUID), Content: cloudharness.UserMessage{Text: "second"},
	}, second.UUID); err != nil {
		t.Fatal(err)
	}

	if err := queue.PurgeSession(ctx, first.SessionUUID); err != nil {
		t.Fatal(err)
	}
	got, _ := takeTestDeliveryFrom(t, queue.turns, second.UUID)
	if got.Turn.SessionUUID != second.SessionUUID {
		t.Fatalf("remaining turn = %+v, want session %s", got.Turn, second.SessionUUID)
	}
	if message, err := queue.fetchOne(ctx, 100*time.Millisecond); err != nil || message != nil {
		t.Fatalf("purged session left a delivery: %t, %v", message != nil, err)
	}
}

func TestHarnessJetStreamPurgeThreadClearsOnlyTargetThread(t *testing.T) {
	ctx := t.Context()
	queue := harnessTestQueue(t)
	root := testDeliveryRef()
	childThread := uuid.NewString()
	childTurn := uuid.NewString()
	sender := queue.InputSender(db.Session{UUID: root.SessionUUID, OrganizationUUID: root.OrganizationUUID, WorkspaceUUID: root.WorkspaceUUID})

	if err := sender.SendToInputQueue(ctx, cloudharness.InputMessage{
		GroupID: cloudharness.ThreadID(root.SessionUUID), Content: cloudharness.UserMessage{Text: "root"},
	}, root.UUID); err != nil {
		t.Fatal(err)
	}
	if err := sender.SendToInputQueue(ctx, cloudharness.InputMessage{
		GroupID: cloudharness.ThreadID(childThread), Content: cloudharness.UserMessage{Text: "child"},
	}, childTurn); err != nil {
		t.Fatal(err)
	}
	if err := sender.SendToInputQueue(ctx, cloudharness.InputMessage{
		GroupID: cloudharness.ThreadID(childThread), Content: cloudharness.ToolResultReady{},
	}, uuid.NewString()); err != nil {
		t.Fatal(err)
	}

	if err := queue.PurgeThread(ctx, root.SessionUUID, childThread); err != nil {
		t.Fatal(err)
	}
	got, subject := takeTestDeliveryFrom(t, queue.turns, root.UUID)
	if got.Turn.ThreadUUID != root.SessionUUID || subject != turnSubject(root.SessionUUID, root.SessionUUID) {
		t.Fatalf("remaining turn = %+v, subject = %q", got.Turn, subject)
	}
	if message, err := queue.fetchOne(ctx, 100*time.Millisecond); err != nil || message != nil {
		t.Fatalf("purged child thread left a delivery: %t, %v", message != nil, err)
	}
}

func TestHarnessJetStreamCarriesMaxSizeUserInput(t *testing.T) {
	ctx := t.Context()
	queue := harnessTestQueue(t)
	ref := testDeliveryRef()
	session := db.Session{UUID: ref.SessionUUID, OrganizationUUID: ref.OrganizationUUID, WorkspaceUUID: ref.WorkspaceUUID}
	thread := cloudharness.ThreadID(ref.SessionUUID)
	sender := queue.InputSender(session)
	maxText := strings.Repeat("<tag>&", sessioncontract.HarnessInputMaxBytes/6)
	maxText += strings.Repeat("a", sessioncontract.HarnessInputMaxBytes-len(maxText))
	if err := sender.SendToInputQueue(ctx, cloudharness.InputMessage{
		GroupID: thread, Content: cloudharness.UserMessage{Text: maxText},
	}, ref.UUID); err != nil {
		t.Fatalf("max-size input rejected: %v", err)
	}
	got, _ := takeTestDeliveryFrom(t, queue.turns, ref.UUID)
	if got.Input == nil || got.Input.Text != maxText {
		t.Fatalf("decoded input length = %d, want %d", len(got.Input.Text), len(maxText))
	}
	oversized := cloudharness.InputMessage{
		GroupID: thread, Content: cloudharness.UserMessage{Text: maxText + "x"},
	}
	if err := sender.SendToInputQueue(ctx, oversized, uuid.NewString()); err == nil {
		t.Fatal("oversized user input was accepted")
	}
}

func takeTestDeliveryFrom(t *testing.T, consumer jetstream.Consumer, wantID string) (deliveryEnvelope, string) {
	t.Helper()
	message, err := fetchConsumer(t.Context(), consumer, time.Second)
	if err != nil || message == nil {
		t.Fatalf("queue fetch: message present %t, error %v", message != nil, err)
	}
	if id := message.Headers().Get(jetstream.MsgIDHeader); id != wantID {
		t.Fatalf("message ID = %q, want %q", id, wantID)
	}
	delivery, err := decodeDelivery(message.Data())
	if err != nil {
		t.Fatal(err)
	}
	if err := message.DoubleAck(t.Context()); err != nil {
		t.Fatal(err)
	}
	return delivery, message.Subject()
}

func testDeliveryRef() db.HarnessTurnRef {
	sessionUUID := uuid.NewString()
	return db.HarnessTurnRef{
		UUID:             uuid.NewString(),
		OrganizationUUID: uuid.NewString(),
		WorkspaceUUID:    uuid.NewString(),
		SessionUUID:      sessionUUID,
		ThreadUUID:       sessionUUID,
	}
}

func TestRecoveryUsesClaimedTurnInput(t *testing.T) {
	ref := testDeliveryRef()
	for _, kind := range []string{userInputKind, toolResultKind, choiceResponseKind, subagentResultKind, budgetResumedKind} {
		if (deliveryEnvelope{Kind: kind}).turnInput(ref) != nil {
			t.Fatalf("unexpected fallback for %s", kind)
		}
	}
	wake := ref
	wake.UUID = uuid.NewString()
	delivery := deliveryEnvelope{Turn: wake, Kind: turnRecoveryKind, Version: deliveryVersion}
	if err := delivery.validate(); err != nil {
		t.Fatal(err)
	}
	input := delivery.turnInput(ref)
	if input == nil || !input.LoadFromDB || input.GroupID != cloudharness.ThreadID(ref.EffectiveThreadUUID()) || delivery.claim(true).InputUUID != wake.UUID {
		t.Fatal(input)
	}
}

func TestQueueClaimSource(t *testing.T) {
	input := deliveryEnvelope{Kind: userInputKind, Turn: testDeliveryRef()}
	if input.claim(false).FromTurnsQueue {
		t.Fatal("direct input flagged as queued")
	}
	resume := input
	resume.Kind = turnRecoveryKind
	if resume.claim(true).FromTurnsQueue {
		t.Fatal("resume flagged as ordinary input")
	}
	work := input.claim(true)
	if nextWork(work, db.HarnessTask{}).FromTurnsQueue {
		t.Fatal("continuation inherited initial queue flag")
	}
	if !work.FromTurnsQueue || work.InputUUID != input.Turn.UUID {
		t.Fatal("missing ordinary queue source")
	}
}

func TestProvisionDeletesLegacyShardedConsumersBeforeCreatingContinuations(t *testing.T) {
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
	connection, err := nats.Connect(server.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(connection.Close)

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	js, err := jetstream.New(connection)
	if err != nil {
		t.Fatal(err)
	}

	legacyStreams := []struct {
		stream    string
		subject   string
		consumers []struct {
			name   string
			filter string
		}
	}{
		{
			stream:  TurnsStreamName,
			subject: turnsWildcardSubject,
			consumers: []struct {
				name   string
				filter string
			}{
				{name: TurnsConsumerName + "_s00", filter: turnsSubjectPrefix + "s00.*.*"},
				{name: TurnsConsumerName + "_s31", filter: turnsSubjectPrefix + "s31.*.*"},
			},
		},
		{
			stream:  ResumesStreamName,
			subject: resumesWildcardSubject,
			consumers: []struct {
				name   string
				filter string
			}{
				{name: ResumesConsumerName + "_s00", filter: resumesSubjectPrefix + "s00.*.*"},
				{name: ResumesConsumerName + "_s31", filter: resumesSubjectPrefix + "s31.*.*"},
			},
		},
	}

	for _, entry := range legacyStreams {
		stream, err := js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
			Name: entry.stream, Subjects: []string{entry.subject}, Retention: jetstream.WorkQueuePolicy,
			Storage: jetstream.FileStorage, Discard: jetstream.DiscardNew, Replicas: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range entry.consumers {
			if _, err := stream.CreateOrUpdateConsumer(ctx, jetstream.ConsumerConfig{
				Durable: c.name, FilterSubject: c.filter, AckPolicy: jetstream.AckExplicitPolicy,
			}); err != nil {
				t.Fatal(err)
			}
		}
	}

	queue, err := Provision(ctx, connection, 1)
	if err != nil {
		t.Fatalf("Provision with legacy shard consumers: %v", err)
	}
	for _, want := range []struct {
		name     string
		consumer jetstream.Consumer
		filter   string
	}{
		{name: TurnsConsumerName, consumer: queue.turns, filter: turnsConsumerFilter},
		{name: ResumesConsumerName, consumer: queue.resumes, filter: resumesConsumerFilter},
		{name: ContinuationsConsumerName, consumer: queue.continuations, filter: continuationsConsumerFilter},
	} {
		info, err := want.consumer.Info(ctx)
		if err != nil {
			t.Fatalf("%s info: %v", want.name, err)
		}
		if info.Config.FilterSubject != want.filter {
			t.Fatalf("%s FilterSubject = %q, want %q", want.name, info.Config.FilterSubject, want.filter)
		}
		if info.Config.MaxAckPending != globalConsumerMaxAckPending {
			t.Fatalf("%s MaxAckPending = %d, want %d", want.name, info.Config.MaxAckPending, globalConsumerMaxAckPending)
		}
	}
	for _, entry := range legacyStreams {
		for _, c := range entry.consumers {
			if _, err := js.Consumer(ctx, entry.stream, c.name); !errors.Is(err, jetstream.ErrConsumerNotFound) {
				t.Fatalf("legacy consumer %s/%s still exists or unexpected error: %v", entry.stream, c.name, err)
			}
		}
	}

	if _, err := Provision(ctx, connection, 1); err != nil {
		t.Fatalf("idempotent Provision: %v", err)
	}
}
