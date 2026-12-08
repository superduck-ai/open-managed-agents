package codesessions

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

type blockingInputSender struct {
	fn func(context.Context, cloudharness.InputMessage, string) error
}

func (s blockingInputSender) SendToInputQueue(ctx context.Context, message cloudharness.InputMessage, dedupID string) error {
	return s.fn(ctx, message, dedupID)
}

func TestDispatchHarnessInputChangesReturnsWithoutBlockingOnJetStream(t *testing.T) {
	sessionUUID := uuid.NewString()
	turnUUID := uuid.NewString()
	choiceUUID := uuid.NewString()
	childThreadUUID := uuid.NewString()

	entered := make(chan string, 4)
	release := make(chan struct{})
	var mu sync.Mutex
	var delivered []string

	creds := newTestSessionCredentials(t, nil)
	service := NewServiceWithCredentials(nil, creds, nil).WithHarnessInputSender(func(db.Session) cloudharness.InputSender {
		return blockingInputSender{fn: func(ctx context.Context, message cloudharness.InputMessage, dedupID string) error {
			entered <- dedupID
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
			mu.Lock()
			delivered = append(delivered, string(message.GroupID)+":"+dedupID)
			mu.Unlock()
			return nil
		}}
	})
	service.eventPayloads = nil

	session := db.Session{
		UUID:             sessionUUID,
		OrganizationUUID: uuid.NewString(),
		WorkspaceUUID:    uuid.NewString(),
		ExternalID:       "sesn_fast",
		ExecutionRuntime: sessioncontract.CloudHarnessRuntime,
	}
	changes := db.SessionEventChanges{
		HarnessEvaluated:      true,
		HarnessActive:         true,
		InputHandoffCompleted: true,
		Events: []db.SessionEvent{
			{UUID: choiceUUID, ExternalID: "sevt_choice", EventType: "user.tool_confirmation", TargetThreadUUID: childThreadUUID},
			{UUID: uuid.NewString(), ExternalID: "sevt_running", EventType: "session.thread_status_running"},
			{UUID: turnUUID, ExternalID: "sevt_msg", EventType: "user.message"},
		},
		DispatchableHarnessTurns: []db.HarnessTurn{
			{
				Ref: db.HarnessTurnRef{
					UUID:             turnUUID,
					OrganizationUUID: session.OrganizationUUID,
					WorkspaceUUID:    session.WorkspaceUUID,
					SessionUUID:      sessionUUID,
					ThreadUUID:       sessionUUID,
				},
				Message: db.HarnessTurnMessage{Text: "hello fast ingress"},
				State:   "queued",
			},
		},
	}

	started := time.Now()
	if err := service.DispatchHarnessInputChanges(t.Context(), session, changes); err != nil {
		t.Fatalf("DispatchHarnessInputChanges failed: %v", err)
	}
	if elapsed := time.Since(started); elapsed > 100*time.Millisecond {
		t.Fatalf("DispatchHarnessInputChanges blocked for %s", elapsed)
	}

	select {
	case firstID := <-entered:
		if firstID != choiceUUID {
			t.Fatalf("first async publish = %q, want %q", firstID, choiceUUID)
		}
	case <-time.After(time.Second):
		t.Fatal("async dispatch did not start")
	}

	close(release)

	deadline := time.Now().Add(time.Second)
	for {
		mu.Lock()
		got := slices.Clone(delivered)
		mu.Unlock()
		service.harnessPubMu.Lock()
		activeGroups := len(service.harnessPubs)
		service.harnessPubMu.Unlock()
		if len(got) == 2 && activeGroups == 0 {
			want := []string{childThreadUUID + ":" + choiceUUID, sessionUUID + ":" + turnUUID}
			if !slices.Equal(got, want) {
				t.Fatalf("delivered = %v, want %v", got, want)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("async dispatch did not settle: delivered=%v activeGroups=%d", got, activeGroups)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestPurgeHarnessSessionCancelsInFlightAsyncPublishBeforePurge(t *testing.T) {
	sessionUUID := uuid.NewString()
	turnUUID := uuid.NewString()
	publishStarted := make(chan struct{})

	var mu sync.Mutex
	var order []string
	record := func(step string) {
		mu.Lock()
		order = append(order, step)
		mu.Unlock()
	}

	creds := newTestSessionCredentials(t, nil)
	service := NewServiceWithCredentials(nil, creds, nil).
		WithHarnessInputSender(func(db.Session) cloudharness.InputSender {
			return blockingInputSender{fn: func(ctx context.Context, _ cloudharness.InputMessage, _ string) error {
				close(publishStarted)
				<-ctx.Done()
				time.Sleep(15 * time.Millisecond)
				record("publish_canceled")
				return ctx.Err()
			}}
		}).
		WithHarnessSessionPurger(func(context.Context, string) error {
			record("session_purged")
			return nil
		})
	service.eventPayloads = nil

	session := db.Session{
		UUID:             sessionUUID,
		OrganizationUUID: uuid.NewString(),
		WorkspaceUUID:    uuid.NewString(),
		ExecutionRuntime: sessioncontract.CloudHarnessRuntime,
	}
	changes := db.SessionEventChanges{
		HarnessEvaluated: true,
		HarnessActive:    true,
		DispatchableHarnessTurns: []db.HarnessTurn{{
			Ref: db.HarnessTurnRef{
				UUID:             turnUUID,
				OrganizationUUID: session.OrganizationUUID,
				WorkspaceUUID:    session.WorkspaceUUID,
				SessionUUID:      sessionUUID,
				ThreadUUID:       sessionUUID,
			},
			Message: db.HarnessTurnMessage{Text: "cancel before purge"},
			State:   "queued",
		}},
	}

	if err := service.DispatchHarnessInputChanges(t.Context(), session, changes); err != nil {
		t.Fatal(err)
	}
	select {
	case <-publishStarted:
	case <-time.After(time.Second):
		t.Fatal("async publish did not start")
	}

	service.PurgeHarnessSession(t.Context(), sessionUUID)

	mu.Lock()
	got := slices.Clone(order)
	mu.Unlock()
	want := []string{"publish_canceled", "session_purged"}
	if !slices.Equal(got, want) {
		t.Fatalf("purge ordering = %v, want %v", got, want)
	}
}

func TestPurgeHarnessThreadDrainsInFlightPublishWithoutCancelingRootTurn(t *testing.T) {
	sessionUUID := uuid.NewString()
	childUUID := uuid.NewString()
	turnUUID := uuid.NewString()
	publishStarted := make(chan struct{})

	var mu sync.Mutex
	var order []string
	record := func(step string) {
		mu.Lock()
		order = append(order, step)
		mu.Unlock()
	}

	creds := newTestSessionCredentials(t, nil)
	service := NewServiceWithCredentials(nil, creds, nil).
		WithHarnessInputSender(func(db.Session) cloudharness.InputSender {
			return blockingInputSender{fn: func(ctx context.Context, _ cloudharness.InputMessage, _ string) error {
				close(publishStarted)
				select {
				case <-time.After(25 * time.Millisecond):
					record("root_published")
					return nil
				case <-ctx.Done():
					record("root_canceled")
					return ctx.Err()
				}
			}}
		}).
		WithHarnessThreadPurger(func(_ context.Context, _ string, gotThread string) error {
			if gotThread == childUUID {
				record("child_thread_purged")
			}
			return nil
		})
	service.eventPayloads = nil

	session := db.Session{
		UUID:             sessionUUID,
		OrganizationUUID: uuid.NewString(),
		WorkspaceUUID:    uuid.NewString(),
		ExecutionRuntime: sessioncontract.CloudHarnessRuntime,
	}
	changes := db.SessionEventChanges{
		HarnessEvaluated: true,
		HarnessActive:    true,
		DispatchableHarnessTurns: []db.HarnessTurn{{
			Ref: db.HarnessTurnRef{
				UUID:             turnUUID,
				OrganizationUUID: session.OrganizationUUID,
				WorkspaceUUID:    session.WorkspaceUUID,
				SessionUUID:      sessionUUID,
				ThreadUUID:       sessionUUID,
			},
			Message: db.HarnessTurnMessage{Text: "keep root turn"},
			State:   "queued",
		}},
	}

	if err := service.DispatchHarnessInputChanges(t.Context(), session, changes); err != nil {
		t.Fatal(err)
	}
	select {
	case <-publishStarted:
	case <-time.After(time.Second):
		t.Fatal("async publish did not start")
	}

	service.PurgeHarnessThread(t.Context(), sessionUUID, childUUID)

	mu.Lock()
	got := slices.Clone(order)
	mu.Unlock()
	want := []string{"root_published", "child_thread_purged"}
	if !slices.Equal(got, want) {
		t.Fatalf("thread purge ordering = %v, want %v", got, want)
	}
}
