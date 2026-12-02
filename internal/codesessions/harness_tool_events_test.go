package codesessions

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type stubHarnessInputSender struct {
	err   error
	calls int
}

func (s *stubHarnessInputSender) SendToInputQueue(_ context.Context, _ cloudharness.InputMessage, _ string) error {
	s.calls++
	return s.err
}

func TestResolveToolEventStatusDispositions(t *testing.T) {
	event := db.HarnessToolEvent{
		Kind:        db.HarnessToolEventKindTerminal,
		SessionUUID: "session-1",
		ThreadUUID:  "thread-1",
		CallUUID:    "call-1",
		ToolUUID:    "tool-1",
	}
	wake := &db.HarnessWake{
		Turn:      db.HarnessTurnRef{UUID: "turn-1", SessionUUID: "session-1", ThreadUUID: "thread-1"},
		InputUUID: "tool-1",
		Kind:      db.HarnessToolResult,
	}

	service := &Service{harnessWake: make(chan struct{}, 1)}
	handler := &Handler{service: service, logger: slog.New(slog.DiscardHandler)}

	if decision, handled := handler.resolveToolEventStatus(t.Context(), event, db.HarnessToolEventReady, nil); handled || decision.Retry {
		t.Fatalf("ready status = (%+v, %t)", decision, handled)
	}
	if decision, handled := handler.resolveToolEventStatus(t.Context(), event, db.HarnessToolEventIgnored, nil); !handled || decision.Retry {
		t.Fatalf("ignored status = (%+v, %t)", decision, handled)
	}
	if decision, handled := handler.resolveToolEventStatus(t.Context(), event, db.HarnessToolEventInFlight, nil); !handled || !decision.Retry || decision.Delay != harnessToolEventInFlightDelay {
		t.Fatalf("in-flight status = (%+v, %t)", decision, handled)
	}
	if decision, handled := handler.resolveToolEventStatus(t.Context(), event, db.HarnessToolEventSettled, nil); !handled || decision.Retry {
		t.Fatalf("settled without wake = (%+v, %t)", decision, handled)
	}

	failingSender := &stubHarnessInputSender{err: errors.New("nats down")}
	service.harnessInputs = func(db.Session) cloudharness.InputSender { return failingSender }
	decision, handled := handler.resolveToolEventStatus(t.Context(), event, db.HarnessToolEventNeedsWake, wake)
	if !handled || !decision.Retry || decision.Delay != harnessToolEventRetryDelay || failingSender.calls != 1 {
		t.Fatalf("wake publish failure = (%+v, %t, calls=%d)", decision, handled, failingSender.calls)
	}
}

func TestPublishHarnessToolEventFallsBackToWakeWithoutDB(t *testing.T) {
	service := &Service{
		harnessWake: make(chan struct{}, 1),
		harnessToolEventPublisher: func(context.Context, db.HarnessToolEvent) error {
			return nil
		},
	}
	handler := &Handler{service: service, logger: slog.New(slog.DiscardHandler)}
	handler.publishHarnessToolEvent(db.SandboxToolCall{UUID: "call-1", State: "succeeded"})
	select {
	case <-service.harnessWake:
	default:
		t.Fatal("missing fallback harness wake when DB is nil")
	}
}
