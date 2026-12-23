package codesessions

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/billing"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	maevents "github.com/superduck-ai/open-managed-agents/internal/managedagentsevents"
)

type HarnessModelFacts struct {
	ProviderCost      *billing.ProviderCost `json:"-"`
	StartedAt         time.Time             `json:"started_at,omitzero"`
	FirstTokenAt      time.Time             `json:"first_token_at,omitzero"`
	EndedAt           time.Time             `json:"ended_at"`
	Usage             ModelRequestUsage     `json:"usage"`
	UpstreamRequestID string                `json:"upstream_request_id,omitempty"`
	ErrorType         string                `json:"error_type,omitempty"`
}

const (
	HarnessModelOpen     = "open"
	HarnessThinkingStart = "thinking_start"
	HarnessThinkingEnd   = "thinking_end"
	HarnessTextDelta     = "text_delta"
	HarnessModelFinish   = "finish"
)

type HarnessModelFrame struct {
	Type   string             `json:"type"`
	Index  int                `json:"index,omitempty"`
	Text   string             `json:"text,omitempty"`
	Result *HarnessModelFinal `json:"result,omitempty"`
}

type HarnessModelBlock struct {
	Index    int    `json:"index"`
	Thinking bool   `json:"thinking,omitempty"`
	Text     string `json:"text,omitempty"`
}

type HarnessModelNext string

const (
	HarnessModelDone       HarnessModelNext = "done"
	HarnessModelTool       HarnessModelNext = "tool"
	HarnessModelUserChoice HarnessModelNext = "user_choice"
	HarnessModelCompacted  HarnessModelNext = "compacted"
)

type HarnessInjectedMessage struct {
	ID     string                     `json:"id"`
	Text   string                     `json:"text"`
	Source *harness.UserMessageSource `json:"source"`
}

type HarnessRequestHeader struct {
	ID     string                `json:"id"`
	Header harness.RequestHeader `json:"header"`
}

type HarnessModelFinal struct {
	Stream              []harness.StreamRecord   `json:"stream,omitempty"`
	SummaryModel        harness.SummaryModel     `json:"summary_model,omitzero"`
	Facts               HarnessModelFacts        `json:"facts"`
	Blocks              []HarnessModelBlock      `json:"blocks,omitempty"`
	AssistantBlocks     []harness.AssistantBlock `json:"assistant_blocks,omitempty"`
	Reasoning           []harness.ReasoningBlock `json:"reasoning,omitempty"`
	Calls               []harness.ToolCall       `json:"calls,omitempty"`
	RequestHeader       *HarnessRequestHeader    `json:"request_header,omitempty"`
	InjectedMessages    []HarnessInjectedMessage `json:"injected_messages,omitempty"`
	ContinueMessages    []HarnessInjectedMessage `json:"continue_messages,omitempty"`
	Next                HarnessModelNext         `json:"next,omitempty"`
	Compact             bool                     `json:"compact,omitempty"`
	HitMaxTokens        bool                     `json:"hit_max_tokens,omitempty"`
	PreCompactionTokens int64                    `json:"pre_compaction_tokens,omitempty"`
	CompactedThroughSeq int64                    `json:"compacted_through_seq,omitempty"`
	Summary             string                   `json:"summary,omitempty"`
	TokenAnchor         *db.HarnessTokenAnchor   `json:"token_anchor,omitempty"`
	DeferredRetry       *db.HarnessLLMRetryState `json:"deferred_retry,omitempty"`
	TerminalError       bool                     `json:"terminal_error,omitempty"`
	PublicErrorType     string                   `json:"public_error_type,omitempty"`
	UserText            string                   `json:"user_text,omitempty"`
	UserInputResolved   bool                     `json:"user_input_resolved,omitempty"`
}

func (s *Service) ApplyHarnessModelFrame(ctx context.Context, request *ModelRequest, frame HarnessModelFrame) error {
	if frame.Index < 0 || frame.Index >= 4096 {
		return ErrProtocol
	}
	switch frame.Type {
	case HarnessThinkingStart:
		return s.StartModelThinking(ctx, request, request.StartID, frame.Index)
	case HarnessThinkingEnd:
		if err := s.EndModelThinking(ctx, request, request.StartID, frame.Index); err != nil && !errors.Is(err, db.ErrWorkerEpochMismatch) {
			s.logger.WarnContext(ctx, "publish completed thinking block", "model_request_start_id", request.StartID, "error", err)
		}
	case HarnessTextDelta:
		s.PublishHarnessModelText(ctx, request, request.StartID, frame.Index, frame.Text)
	case HarnessModelFinish:
		if frame.Result == nil || frame.Result.Facts.EndedAt.IsZero() || (frame.Result.Facts.ErrorType == "" && frame.Result.Next == "") {
			return ErrProtocol
		}
		return s.EndModelRequest(ctx, request, frame.Result.requestResult(request))
	default:
		return ErrProtocol
	}
	return nil
}

func (s *Service) AbortHarnessModelStream(ctx context.Context, request *ModelRequest, facts HarnessModelFacts) {
	request.harnessDrained = errors.Is(context.Cause(ctx), ErrHarnessDrainTimeout)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if facts.EndedAt.IsZero() {
		facts.EndedAt = time.Now().UTC().Truncate(time.Microsecond)
	}
	facts.ErrorType = "incomplete_response"
	result := (HarnessModelFinal{Facts: facts}).requestResult(request)
	if err := s.EndModelRequest(ctx, request, result); err != nil && !errors.Is(err, db.ErrWorkerEpochMismatch) {
		s.logger.WarnContext(ctx, "close interrupted harness model stream", "model_request_start_id", request.StartID, "error", err)
	}
}

func (f HarnessModelFinal) requestResult(request *ModelRequest) ModelRequestResult {
	result := ModelRequestResult{
		EndedAt: f.Facts.EndedAt, Usage: f.Facts.Usage, ProviderCost: f.Facts.ProviderCost,
		UpstreamRequestID: f.Facts.UpstreamRequestID, ErrorType: f.Facts.ErrorType,
		harnessNext:                f.Next,
		harnessStream:              f.Stream,
		harnessAssistantBlocks:     f.AssistantBlocks,
		harnessReasoning:           f.Reasoning,
		harnessCompact:             f.Compact,
		harnessHitMaxTokens:        f.HitMaxTokens,
		harnessPreCompactionTokens: f.PreCompactionTokens,
		harnessCompactionSummary:   f.Summary,
		harnessSummaryModel:        f.SummaryModel,
		harnessCompactedThroughSeq: f.CompactedThroughSeq,
		harnessTokenAnchor:         f.TokenAnchor,
		harnessDeferredRetry:       f.DeferredRetry,
		harnessTerminalError:       f.TerminalError,
		harnessPublicErrorType:     f.PublicErrorType,
		harnessUserText:            f.UserText,
		harnessUserInputResolved:   f.UserInputResolved,
	}
	if f.RequestHeader != nil {
		result.harnessRequestHeader = &harness.MessageWithID{
			ID:      f.RequestHeader.ID,
			Message: f.RequestHeader.Header,
		}
	}
	if len(f.InjectedMessages) > 0 {
		result.harnessInjectedMessages = toHarnessMessagesWithID(f.InjectedMessages)
	}
	if len(f.ContinueMessages) > 0 {
		result.harnessContinueMessages = toHarnessMessagesWithID(f.ContinueMessages)
	}
	if len(f.Calls) > 0 {
		result.ToolUseIDs = make([]string, 0, len(f.Calls))
		result.ToolUses = make([]ModelRequestToolUse, 0, len(f.Calls))
		for _, call := range f.Calls {
			id := string(call.ID)
			result.ToolUseIDs = append(result.ToolUseIDs, id)
			result.ToolUses = append(result.ToolUses, ModelRequestToolUse{ID: id, Name: call.Name, Input: json.RawMessage(call.Arguments)})
		}
	}
	for _, block := range f.Blocks {
		message := ModelRequestMessage{Type: "agent.message", Content: []ModelRequestContent{{Type: "text", Text: &block.Text}}}
		if block.Thinking {
			message.Type, message.Content = "agent.thinking", nil
		}
		message.ID = maevents.StableAssistantEventID(request.CodeSessionID, request.StartID, block.Index, message.Type)
		result.Messages = append(result.Messages, message)
	}
	return result
}

func toHarnessMessagesWithID(items []HarnessInjectedMessage) []harness.MessageWithID {
	out := make([]harness.MessageWithID, 0, len(items))
	for _, item := range items {
		out = append(out, harness.MessageWithID{
			ID:      item.ID,
			Message: harness.UserMessage{Text: item.Text, Source: item.Source},
		})
	}
	return out
}
