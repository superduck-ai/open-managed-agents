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

type streamTextBlock struct {
	id    string
	text  strings.Builder
	ended bool
}

type assembledStreamBlock struct {
	kind      string
	text      *streamTextBlock
	reasoning *reasoningEntry
	tool      *toolInputBlock
}

type assistantBlockAssembler struct {
	entries    []assembledStreamBlock
	activeText map[string]*streamTextBlock
	reasoning  reasoningBlocks
	tools      toolInputs
}

func (a *assistantBlockAssembler) startText(id string) *streamTextBlock {
	if id != "" {
		if a.activeText == nil {
			a.activeText = make(map[string]*streamTextBlock)
		}
		if existing, ok := a.activeText[id]; ok {
			return existing
		}
		block := &streamTextBlock{id: id}
		a.activeText[id] = block
		a.entries = append(a.entries, assembledStreamBlock{kind: harness.AssistantBlockTypeText, text: block})
		return block
	}
	if len(a.entries) > 0 {
		last := a.entries[len(a.entries)-1]
		if last.kind == harness.AssistantBlockTypeText && last.text != nil && last.text.id == "" && !last.text.ended {
			return last.text
		}
	}
	block := &streamTextBlock{}
	a.entries = append(a.entries, assembledStreamBlock{kind: harness.AssistantBlockTypeText, text: block})
	return block
}

func (a *assistantBlockAssembler) appendTextDelta(id, delta string) {
	block := a.startText(id)
	if block.ended {
		return
	}
	block.text.WriteString(delta)
}

func (a *assistantBlockAssembler) endText(id string) {
	if id != "" {
		if block, ok := a.activeText[id]; ok {
			block.ended = true
		}
		return
	}
	if len(a.entries) > 0 {
		last := a.entries[len(a.entries)-1]
		if last.kind == harness.AssistantBlockTypeText && last.text != nil && last.text.id == "" {
			last.text.ended = true
		}
	}
}

func (a *assistantBlockAssembler) startReasoning(id, delta string, metadata fantasysdk.ProviderMetadata) fantasysdk.ReasoningContent {
	entry, content := a.reasoning.start(id, delta, metadata)
	a.entries = append(a.entries, assembledStreamBlock{kind: harness.AssistantBlockTypeReasoning, reasoning: entry})
	return content
}

func (a *assistantBlockAssembler) startToolInput(id, name string) error {
	block, err := a.tools.start(id, name)
	if err != nil {
		return err
	}
	a.entries = append(a.entries, assembledStreamBlock{kind: harness.AssistantBlockTypeToolCall, tool: block})
	return nil
}

func (a *assistantBlockAssembler) confirmToolCall(call harness.ToolCall) error {
	block, added, err := a.tools.confirm(call)
	if err != nil {
		return err
	}
	if added {
		a.entries = append(a.entries, assembledStreamBlock{kind: harness.AssistantBlockTypeToolCall, tool: block})
	}
	return nil
}

func (a *assistantBlockAssembler) blocks(finishReason harness.FinishReason) []harness.AssistantBlock {
	if len(a.entries) == 0 {
		return nil
	}
	dropToolCalls := finishReason == harness.FinishReasonMaxTokens
	blocks := make([]harness.AssistantBlock, 0, len(a.entries))
	for _, entry := range a.entries {
		switch entry.kind {
		case harness.AssistantBlockTypeText:
			if entry.text != nil && entry.text.text.Len() > 0 {
				blocks = append(blocks, harness.TextAssistantBlock(entry.text.text.String()))
			}
		case harness.AssistantBlockTypeReasoning:
			if entry.reasoning != nil && entry.reasoning.ended {
				blocks = append(blocks, harness.ReasoningAssistantBlock(reasoningBlockFromContent(entry.reasoning.content)))
			}
		case harness.AssistantBlockTypeToolCall:
			if !dropToolCalls && entry.tool != nil && entry.tool.confirmed {
				blocks = append(blocks, harness.ToolCallAssistantBlock(entry.tool.call))
			}
		}
	}
	if len(blocks) == 0 {
		return nil
	}
	return blocks
}

func (a *assistantBlockAssembler) interruptedBlocks() []harness.AssistantBlock {
	if len(a.entries) == 0 {
		return nil
	}
	blocks := make([]harness.AssistantBlock, 0, len(a.entries))
	for _, entry := range a.entries {
		switch entry.kind {
		case harness.AssistantBlockTypeText:
			if entry.text != nil && strings.TrimSpace(entry.text.text.String()) != "" {
				blocks = append(blocks, harness.TextAssistantBlock(entry.text.text.String()))
			}
		case harness.AssistantBlockTypeReasoning:
			if entry.reasoning == nil {
				continue
			}
			block := reasoningBlockFromContent(entry.reasoning.content)
			if strings.TrimSpace(block.Text) != "" || block.RedactedData != "" || block.ResponsesData != nil {
				blocks = append(blocks, harness.ReasoningAssistantBlock(block))
			}
		}
	}
	if len(blocks) == 0 {
		return nil
	}
	return blocks
}

func readModelStream(
	parentCtx context.Context,
	stream fantasysdk.StreamResponse,
	callbacks StreamCallbacks,
	allowMaxTokens bool,
	watchdog *streamWatchdog,
	idleTimeout time.Duration,
) (harness.ModelCompleted, error) {
	var assembler assistantBlockAssembler
	var streamLog deltaLog
	var finish *fantasysdk.StreamPart
	for part := range stream {
		if watchdog != nil {
			watchdog.beat()
		}
		if err := processStreamPart(part, &assembler, &finish, callbacks); err != nil {
			if watchdog != nil && watchdog.timedOut.Load() && parentCtx.Err() == nil {
				return harness.ModelCompleted{}, idleTimeoutError(idleTimeout)
			}
			return harness.ModelCompleted{}, err
		}
		streamLog.observe(part, &assembler)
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
	if err := validateFinish(finish.FinishReason, &assembler.tools, allowMaxTokens); err != nil {
		return harness.ModelCompleted{}, err
	}
	finishReason := mapFinishReason(finish.FinishReason)
	return harness.ModelCompleted{
		Stream:       streamLog.records,
		Message:      harness.NewAssistantMessage(assembler.blocks(finishReason)),
		FinishReason: finishReason,
		Usage:        fantasyUsage(finish.Usage),
	}, nil
}

func processStreamPart(
	part fantasysdk.StreamPart,
	assembler *assistantBlockAssembler,
	finish **fantasysdk.StreamPart,
	callbacks StreamCallbacks,
) error {
	switch part.Type {
	case fantasysdk.StreamPartTypeKeepalive:
		return nil
	case fantasysdk.StreamPartTypeTextStart:
		assembler.startText(part.ID)
	case fantasysdk.StreamPartTypeTextDelta:
		assembler.appendTextDelta(part.ID, part.Delta)
		if callbacks.OnTextDelta != nil {
			return callbacks.OnTextDelta(part.ID, part.Delta)
		}
	case fantasysdk.StreamPartTypeTextEnd:
		assembler.endText(part.ID)
	case fantasysdk.StreamPartTypeReasoningStart:
		content := assembler.startReasoning(part.ID, part.Delta, part.ProviderMetadata)
		if callbacks.OnReasoningStart != nil {
			return callbacks.OnReasoningStart(part.ID, content)
		}
	case fantasysdk.StreamPartTypeReasoningDelta:
		assembler.reasoning.delta(part.ID, part.Delta, part.ProviderMetadata)
		if callbacks.OnReasoningDelta != nil {
			return callbacks.OnReasoningDelta(part.ID, part.Delta)
		}
	case fantasysdk.StreamPartTypeReasoningEnd:
		if content, ok := assembler.reasoning.end(part.ID, part.ProviderMetadata); ok && callbacks.OnReasoningEnd != nil {
			return callbacks.OnReasoningEnd(part.ID, content)
		}
	case fantasysdk.StreamPartTypeToolInputStart:
		if part.ProviderExecuted {
			return llm.NewError(llm.CodeMalformedResponse, "harness supports client tool calls only", nil)
		}
		return assembler.startToolInput(part.ID, part.ToolCallName)
	case fantasysdk.StreamPartTypeToolInputDelta:
		return assembler.tools.delta(part.ID, part.Delta)
	case fantasysdk.StreamPartTypeToolInputEnd:
		return assembler.tools.end(part.ID)
	case fantasysdk.StreamPartTypeToolCall:
		if part.ProviderExecuted {
			return llm.NewError(llm.CodeMalformedResponse, "harness supports client tool calls only", nil)
		}
		return assembler.confirmToolCall(harness.ToolCall{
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

func validateFinish(reason fantasysdk.FinishReason, tools *toolInputs, allowMaxTokens bool) error {
	switch reason {
	case fantasysdk.FinishReasonStop:
		if tools.anyStarted() {
			return llm.NewError(llm.CodeMalformedResponse, "model stopped with a tool call", nil)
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

type deltaLog struct {
	records []harness.StreamRecord
	lastMS  int64
}

func (l *deltaLog) observe(part fantasysdk.StreamPart, a *assistantBlockAssembler) {
	var c harness.StreamRecord
	delta := part.Delta
	switch part.Type {
	case fantasysdk.StreamPartTypeTextDelta:
		c.Type = "text-chunks"
	case fantasysdk.StreamPartTypeReasoningStart, fantasysdk.StreamPartTypeReasoningDelta:
		c.Type = "reasoning-chunks"
	case fantasysdk.StreamPartTypeToolInputDelta, fantasysdk.StreamPartTypeToolCall:
		c.Type = "tool-call-chunks"
		c.ID = harness.ToolCallID(part.ID)
		block := a.tools.byID[c.ID]
		c.Name = block.call.Name
		if part.Type == fantasysdk.StreamPartTypeToolCall {
			if block.arguments.Len() != 0 {
				return
			}
			delta = block.call.Arguments
		}
	default:
		return
	}
	if delta == "" && part.Type != fantasysdk.StreamPartTypeReasoningStart {
		return
	}
	for i := len(a.entries) - 1; i >= 0; i-- {
		b := a.entries[i]
		if (c.Type == "text-chunks" && b.text != nil && b.text.id == part.ID) || (c.Type == "reasoning-chunks" && b.reasoning != nil && b.reasoning == a.reasoning.active[part.ID]) || (c.Type == "tool-call-chunks" && b.tool != nil && b.tool.call.ID == c.ID) {
			c.Index = i
			l.appendDelta(c, delta, time.Now().UnixMilli())
			return
		}
	}
}

func (l *deltaLog) appendDelta(c harness.StreamRecord, delta string, now int64) {
	gap := now - l.lastMS
	l.lastMS = now
	n := len(l.records)
	if n == 0 || l.records[n-1].Type != c.Type || l.records[n-1].Index != c.Index || l.records[n-1].ID != c.ID {
		c.Time = now
		c.DT = []int64{}
		l.records = append(l.records, c)
	} else {
		l.records[n-1].DT = append(l.records[n-1].DT, gap)
	}
	last := &l.records[len(l.records)-1]
	if c.ID != "" {
		last.Args = append(last.Args, delta)
	} else {
		last.Texts = append(last.Texts, delta)
	}
}
