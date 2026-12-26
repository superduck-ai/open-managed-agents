package harnessworker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"

	h "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/promptctx"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestInvalidInjectionFailsBeforeModelStart(t *testing.T) {
	worker, starter := newDirectTestWorker("http://127.0.0.1:1")
	bad := h.NewUserMessage("bad", nil)
	bad.Source = &h.UserMessageSource{Kind: h.MessageSourceRuntimeContext, Form: h.ContextFormNotice}
	ext := promptctx.NewPreStepInjectorExtension("invalid", 20, func(context.Context, h.PreStepRequest) ([]h.InjectedMessage, error) {
		return []h.InjectedMessage{{ID: "bad", Message: bad}}, nil
	})
	if _, err := worker.WithExtensions(ext); err != nil {
		t.Fatal(err)
	}
	claim := db.HarnessTurnClaim{Lease: db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "invalid-injection"}}, CodeSession: db.CodeSession{ExternalID: "test", Model: "test"}}
	user := h.NewUserMessage("hello", nil)
	_, committed, err := worker.runModelStep(t.Context(), modelStepRequest{
		claim: claim, config: modelConfig{id: "test", prompt: "work", maxOutputTokens: 1024, contextWindow: 128000},
		history: []h.Message{user}, inputs: []h.StepInput{{Message: h.InputMessage{GroupID: "thread", Content: user}}},
	})
	if !errors.Is(err, codesessions.ErrInvalidHarnessInjection) || !errors.Is(err, codesessions.ErrProtocol) || committed || len(starter.sessions) != 0 || !shouldFailStep(claim, err) {
		t.Fatalf("err=%v committed=%t requests=%d", err, committed, len(starter.sessions))
	}
}

func TestModelStepRecoveryBound(t *testing.T) {
	for _, kind := range []string{"", db.HarnessModelTask, db.HarnessCompactionContinueTask, db.HarnessTurnContinueTask} {
		claim := db.HarnessTurnClaim{Attempts: db.HarnessModelAttempts + 1, Task: db.HarnessTask{Kind: kind}}
		if _, err := new(Worker).executeWork(t.Context(), claim, "", deliveryEnvelope{}); !errors.Is(err, errStepAttemptsExhausted) {
			t.Fatalf("kind=%q err=%v", kind, err)
		}
		claim.Attempts--
		if !shouldFailStep(claim, errors.New("unsettled")) {
			t.Fatal("unbounded recovery")
		}
		claim.Attempts--
		if shouldFailStep(claim, codesessions.ErrProtocol) {
			t.Fatal("unexpected early stop")
		}
		if !shouldFailStep(claim, fmt.Errorf("commit: %w", codesessions.ErrInvalidHarnessInjection)) {
			t.Fatal("retried invalid message")
		}
	}
	for _, kind := range []string{db.HarnessToolTask, db.HarnessCompactionTask, db.HarnessSubagentTask} {
		if shouldFailStep(db.HarnessTurnClaim{Attempts: 99, Task: db.HarnessTask{Kind: kind}}, nil) {
			t.Fatal(kind)
		}
	}
}

type failureStarter struct {
	modelTurnStarter
	err   error
	calls int
}

func (s *failureStarter) FailHarnessStep(context.Context, db.HarnessTurnClaim) error {
	s.calls++
	return s.err
}

func TestStepFailureAcknowledgedOnlyAfterSettlement(t *testing.T) {
	for _, failure := range []error{db.ErrWorkerEpochMismatch, nil} {
		starter := &failureStarter{err: failure}
		worker := Worker{turnStarter: starter, logger: slog.Default()}
		msg := &stubSettleMsg{}
		err := worker.failRunningStep(t.Context(), db.HarnessTurnClaim{}, msg, codesessions.ErrInvalidHarnessInjection)
		if starter.calls != 1 || (failure == nil) != (msg.acked == 1) || err == nil || (failure != nil && !errors.Is(err, failure)) || errors.Is(err, errNeedsRedelivery) != (failure != nil) {
			t.Fatalf("calls=%d ack=%d err=%v", starter.calls, msg.acked, err)
		}
	}
}
