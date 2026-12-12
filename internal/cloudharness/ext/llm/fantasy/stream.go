package fantasy

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	fantasysdk "charm.land/fantasy"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/llm"
)

func readModelStream(
	parentCtx context.Context,
	stream fantasysdk.StreamResponse,
	callbacks StreamCallbacks,
	allowMaxTokens bool,
	watchdog *streamWatchdog,
	idleTimeout time.Duration,
) (harness.ModelCompleted, error) {
	var text strings.Builder
	var tools toolInputs
	var reasoning reasoningBlocks
	var finish *fantasysdk.StreamPart
	for part := range stream {
		if watchdog != nil {
			watchdog.beat()
		}
		if err := processStreamPart(part, &text, &tools, &reasoning, &finish, callbacks); err != nil {
			if watchdog != nil && watchdog.timedOut.Load() && parentCtx.Err() == nil {
				return harness.ModelCompleted{}, idleTimeoutError(idleTimeout)
			}
			return harness.ModelCompleted{}, err
		}
	}
	if watchdog != nil && watchdog.timedOut.Load() && parentCtx.Err() == nil {
		return harness.ModelCompleted{}, idleTimeoutError(idleTimeout)
	}
	if finish == nil {
		if parentCtx.Err() != nil {
			return harness.ModelCompleted{}, NormalizeError(parentCtx.Err(), time.Now())
		}
		return harness.ModelCompleted{}, llm.NewError(llm.CodeStreamClosed, "model stream ended without a finish reason", io.ErrUnexpectedEOF)
	}
	if err := validateFinish(finish.FinishReason, &tools, text.Len() > 0, allowMaxTokens); err != nil {
		return harness.ModelCompleted{}, err
	}
	finishReason := mapFinishReason(finish.FinishReason)
	var calls []harness.ToolCall
	if finishReason != harness.FinishReasonMaxTokens {
		calls = tools.calls()
	}
	return harness.ModelCompleted{
		Message: harness.AssistantMessage{
			Text:      text.String(),
			Reasoning: reasoning.blocks(),
			Calls:     calls,
		},
		FinishReason: finishReason,
		Usage:        fantasyUsage(finish.Usage),
	}, nil
}

func processStreamPart(
	part fantasysdk.StreamPart,
	text *strings.Builder,
	tools *toolInputs,
	reasoning *reasoningBlocks,
	finish **fantasysdk.StreamPart,
	callbacks StreamCallbacks,
) error {
	switch part.Type {
	case fantasysdk.StreamPartTypeKeepalive:
		return nil
	case fantasysdk.StreamPartTypeTextDelta:
		text.WriteString(part.Delta)
		if callbacks.OnTextDelta != nil {
			return callbacks.OnTextDelta(part.ID, part.Delta)
		}
	case fantasysdk.StreamPartTypeReasoningStart:
		content := reasoning.start(part.ID, part.Delta, part.ProviderMetadata)
		if callbacks.OnReasoningStart != nil {
			return callbacks.OnReasoningStart(part.ID, content)
		}
	case fantasysdk.StreamPartTypeReasoningDelta:
		reasoning.delta(part.ID, part.Delta, part.ProviderMetadata)
	case fantasysdk.StreamPartTypeReasoningEnd:
		if content, ok := reasoning.end(part.ID, part.ProviderMetadata); ok && callbacks.OnReasoningEnd != nil {
			return callbacks.OnReasoningEnd(part.ID, content)
		}
	case fantasysdk.StreamPartTypeToolInputStart:
		if part.ProviderExecuted {
			return llm.NewError(llm.CodeMalformedResponse, "harness supports client tool calls only", nil)
		}
		return tools.start(part.ID, part.ToolCallName)
	case fantasysdk.StreamPartTypeToolInputDelta:
		return tools.delta(part.ID, part.Delta)
	case fantasysdk.StreamPartTypeToolInputEnd:
		return tools.end(part.ID)
	case fantasysdk.StreamPartTypeToolCall:
		if part.ProviderExecuted {
			return llm.NewError(llm.CodeMalformedResponse, "harness supports client tool calls only", nil)
		}
		return tools.confirm(harness.ToolCall{
			ID:        harness.ToolCallID(part.ID),
			Name:      part.ToolCallName,
			Arguments: part.ToolCallInput,
		})
	case fantasysdk.StreamPartTypeFinish:
		copied := part
		*finish = &copied
	case fantasysdk.StreamPartTypeError:
		if part.Error != nil {
			return NormalizeError(part.Error, time.Now())
		}
		return llm.NewError(llm.CodeMalformedResponse, "model stream returned an error without details", nil)
	}
	return nil
}

func validateFinish(reason fantasysdk.FinishReason, tools *toolInputs, hasText, allowMaxTokens bool) error {
	switch reason {
	case fantasysdk.FinishReasonStop:
		if tools.anyStarted() {
			return llm.NewError(llm.CodeMalformedResponse, "model stopped with a tool call", nil)
		}
		if !hasText {
			return llm.NewError(llm.CodeEmptyResponse, "model stopped with an empty response", nil)
		}
	case fantasysdk.FinishReasonContentFilter:
		return llm.NewError(llm.CodeContentRefused, "model refused to complete the request", nil)
	case fantasysdk.FinishReasonLength:
		if !allowMaxTokens {
			return llm.NewError(llm.CodeMalformedResponse, fmt.Sprintf("unexpected model stream finish reason %q", reason), nil)
		}
	case fantasysdk.FinishReasonToolCalls:
		if !tools.allConfirmed() {
			return llm.NewError(llm.CodeMalformedResponse, "incomplete tool call in model stream", nil)
		}
	default:
		return llm.NewError(llm.CodeMalformedResponse, fmt.Sprintf("unexpected model stream finish reason %q", reason), nil)
	}
	return nil
}

func mapFinishReason(reason fantasysdk.FinishReason) harness.FinishReason {
	switch reason {
	case fantasysdk.FinishReasonStop:
		return harness.FinishReasonStop
	case fantasysdk.FinishReasonToolCalls:
		return harness.FinishReasonToolCalls
	case fantasysdk.FinishReasonLength:
		return harness.FinishReasonMaxTokens
	default:
		return ""
	}
}
