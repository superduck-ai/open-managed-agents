package codesessions

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

const (
	sandboxSettlementBudget  = 30 * time.Second
	sandboxSettlementAttempt = 5 * time.Second
	sandboxUnavailableResult = "TOOL_RESULT_UNAVAILABLE: The sandbox finished the tool but its output could not be delivered. Check the current state before retrying any action with side effects."
)

func sandboxResultText(text string) string {
	return strings.ReplaceAll(strings.ToValidUTF8(text, "\uFFFD"), "\x00", "\uFFFD")
}

func permanentResultError(err error) bool {
	var state interface{ SQLState() string }
	return errors.Is(err, errToolCallResult) || errors.As(err, &state) && strings.HasPrefix(state.SQLState(), "22")
}

func settlementDelay(age time.Duration) time.Duration {
	switch {
	case age >= sandboxSettlementBudget:
		return 0
	case age >= 6*time.Second:
		return min(8*time.Second, sandboxSettlementBudget-age)
	case age >= 2*time.Second:
		return 4 * time.Second
	default:
		return harnessToolEventRetryDelay
	}
}

type sandboxSettlement struct {
	result   sessioncontract.HarnessToolResult
	receipt  db.HarnessToolEventSettlement
	decision HarnessToolEventDecision
	failure  error
	ignored  bool
	degraded bool
}

type sandboxResultLoader func(context.Context) (sessioncontract.HarnessToolResult, error)
type sandboxResultWriter func(context.Context, sessioncontract.HarnessToolResult) (db.HarnessToolEventSettlement, error)

func settleSandboxOutput(ctx context.Context, finished time.Time, load sandboxResultLoader, write sandboxResultWriter) sandboxSettlement {
	var s sandboxSettlement
	attempt, cancel := context.WithTimeout(ctx, sandboxSettlementAttempt)
	defer cancel()
	s.result, s.failure = load(attempt)
	if s.failure == nil {
		s.receipt, s.failure = write(attempt, s.result)
		s.ignored = errors.Is(s.failure, db.ErrNotFound)
		if s.failure == nil || s.ignored {
			return s
		}
	}
	if ctx.Err() != nil {
		s.decision = HarnessToolEventDecision{Retry: true, Delay: harnessToolEventRetryDelay}
		return s
	}
	if delay := settlementDelay(time.Since(finished)); delay > 0 && !permanentResultError(s.failure) {
		s.decision = HarnessToolEventDecision{Retry: true, Delay: delay}
		return s
	}
	s.degraded = true
	s.result = sessioncontract.HarnessToolResult{Failed: true, Text: sandboxUnavailableResult}
	fallback, stop := context.WithTimeout(ctx, sandboxSettlementAttempt)
	defer stop()
	receipt, err := write(fallback, s.result)
	s.receipt = receipt
	if err != nil {
		s.failure = err
		s.ignored = errors.Is(err, db.ErrNotFound)
		if !s.ignored {
			s.decision = HarnessToolEventDecision{Retry: true, Delay: sandboxSettlementBudget}
		}
	}
	return s
}

func (h *Handler) settleSandboxEvent(ctx context.Context, sink harnessToolEventSettler, code db.CodeSession, inspection db.HarnessToolEventInspection, call db.SandboxToolCall, finished time.Time) sandboxSettlement {
	return settleSandboxOutput(ctx, finished, func(c context.Context) (sessioncontract.HarnessToolResult, error) {
		if err := h.restoreToolCallResult(c, &call); err != nil {
			return sessioncontract.HarnessToolResult{}, err
		}
		return harnessSandboxResultWithSpill(c, call, h.toolSpillStore(code), code.SessionExternalID), nil
	}, func(c context.Context, result sessioncontract.HarnessToolResult) (db.HarnessToolEventSettlement, error) {
		return sink.SettleWaitingHarnessTool(c, code, inspection.Turn, newHarnessToolOutcome(call.ThreadID, inspection.Tool, result))
	})
}
