package codesessions

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func TestHandleSandboxToolExecutionIgnoresNonSandboxPoolAndRetriesWithoutDB(t *testing.T) {
	service := &Service{}
	handler := &Handler{service: service, logger: slog.New(slog.DiscardHandler)}

	if decision := handler.handleSandboxToolExecution(t.Context(), db.HarnessToolExecution{Pool: sessioncontract.HarnessToolPoolSandbox}); !decision.Retry || decision.Delay != harnessToolEventRetryDelay {
		t.Fatalf("missing DB decision = %+v, want retry", decision)
	}

	handler.db = &db.DB{}
	if decision := handler.handleSandboxToolExecution(t.Context(), db.HarnessToolExecution{Pool: sessioncontract.HarnessToolPoolMCP}); decision.Retry {
		t.Fatalf("non-sandbox pool decision = %+v, want immediate ack", decision)
	}
}

func TestNotifyHarnessBatchReadyPublishesWhenBatchReady(t *testing.T) {
	var gotSession, gotThread, gotMessage string
	service := &Service{
		harnessBatchReadyPublisher: func(sessionUUID, threadUUID, messageID string) error {
			gotSession, gotThread, gotMessage = sessionUUID, threadUUID, messageID
			return nil
		},
	}
	handler := &Handler{service: service, logger: slog.New(slog.DiscardHandler)}

	handler.notifyHarnessBatchReady(t.Context(), "sess-1", "thread-1", db.HarnessToolEventSettlement{BatchReady: false, MessageID: "msg-1"})
	if gotMessage != "" {
		t.Fatalf("unexpected publish when BatchReady is false: %q", gotMessage)
	}

	handler.notifyHarnessBatchReady(t.Context(), "sess-1", "thread-1", db.HarnessToolEventSettlement{BatchReady: true, MessageID: "msg-1"})
	if gotSession != "sess-1" || gotThread != "thread-1" || gotMessage != "msg-1" {
		t.Fatalf("published = (%q, %q, %q)", gotSession, gotThread, gotMessage)
	}
}

func TestPublishDispatchableHarnessToolExecutionsNoopsWithoutPublisher(t *testing.T) {
	handler := &Handler{service: &Service{}, logger: slog.New(slog.DiscardHandler)}
	if err := handler.publishDispatchableHarnessToolExecutions(context.Background()); err != nil {
		t.Fatalf("unexpected error without publisher: %v", err)
	}
	if err := handler.replayUnsettledHarnessToolEvents(context.Background()); err != nil {
		t.Fatalf("unexpected error without tool event publisher: %v", err)
	}
	if err := handler.maintainHarnessSandboxProvisions(context.Background()); err != nil {
		t.Fatalf("unexpected error without provision db: %v", err)
	}
}

func TestAsyncSandboxProvisionConfigurationAndErrorFormatting(t *testing.T) {
	svc := (&Service{}).WithSandboxProvisionTimeout(5 * time.Minute)
	if svc.sandboxProvisionTimeout != 5*time.Minute {
		t.Fatalf("unexpected provision timeout: %s", svc.sandboxProvisionTimeout)
	}
	if got := formatFailedSandboxProvisionToolText(""); got != "Sandbox provisioning failed." {
		t.Fatalf("empty reason text = %q", got)
	}
	if got := formatFailedSandboxProvisionToolText("invalid package"); got != "Sandbox provisioning failed: invalid package" {
		t.Fatalf("reason text = %q", got)
	}
	svc.harnessToolExecuteWake = make(chan struct{}, 1)
	handler := &Handler{service: svc, logger: slog.New(slog.DiscardHandler)}
	handler.OnSandboxProvisionReady(t.Context(), "cs-1", 1)
	select {
	case <-svc.harnessToolExecuteWake:
	default:
		t.Fatal("OnSandboxProvisionReady did not trigger harnessToolExecuteWake")
	}
}
