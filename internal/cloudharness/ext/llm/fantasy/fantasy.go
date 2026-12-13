package fantasy

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	fantasysdk "charm.land/fantasy"
	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/llm"
)

const (
	offloadedImagePlaceholder = "[Earlier image omitted to preserve context budget]"
	DefaultStreamIdleTimeout  = llm.DefaultStreamIdleTimeout
)

type FantasyModel struct {
	model             fantasysdk.LanguageModel
	tools             []fantasysdk.Tool
	systemPrompt      string
	runtimeReminder   string
	maxOutputTokens   *int64
	temperature       *float64
	topP              *float64
	topK              *int64
	presencePenalty   *float64
	frequencyPenalty  *float64
	headers           map[string]string
	userAgent         string
	providerOptions   fantasysdk.ProviderOptions
	callbacks         StreamCallbacks
	allowMaxTokens    bool
	routeProvider     string
	routeModel        string
	prefixBinding     bool
	streamIdleTimeout time.Duration
}

type StreamCallbacks struct {
	OnTextDelta      fantasysdk.OnTextDeltaFunc
	OnReasoningStart fantasysdk.OnReasoningStartFunc
	OnReasoningEnd   fantasysdk.OnReasoningEndFunc
}

func NewModel(model fantasysdk.LanguageModel, tools []fantasysdk.Tool) *FantasyModel {
	return &FantasyModel{model: model, tools: tools}
}

func (m *FantasyModel) WithSystemPrompt(prompt string) *FantasyModel {
	model := *m
	model.systemPrompt = prompt
	return &model
}

func (m *FantasyModel) WithRuntimeReminder(reminder string) *FantasyModel {
	model := *m
	model.runtimeReminder = reminder
	return &model
}

func (m *FantasyModel) WithMaxOutputTokens(maxTokens *int64) *FantasyModel {
	model := *m
	model.maxOutputTokens = maxTokens
	return &model
}

func (m *FantasyModel) WithTemperature(temperature *float64) *FantasyModel {
	model := *m
	model.temperature = temperature
	return &model
}

func (m *FantasyModel) WithTopP(topP *float64) *FantasyModel {
	model := *m
	model.topP = topP
	return &model
}

func (m *FantasyModel) WithTopK(topK *int64) *FantasyModel {
	model := *m
	model.topK = topK
	return &model
}

func (m *FantasyModel) WithPresencePenalty(penalty *float64) *FantasyModel {
	model := *m
	model.presencePenalty = penalty
	return &model
}

func (m *FantasyModel) WithFrequencyPenalty(penalty *float64) *FantasyModel {
	model := *m
	model.frequencyPenalty = penalty
	return &model
}

func (m *FantasyModel) WithHeaders(headers map[string]string) *FantasyModel {
	model := *m
	model.headers = cloneHeaders(headers)
	return &model
}

func (m *FantasyModel) WithUserAgent(userAgent string) *FantasyModel {
	model := *m
	model.userAgent = userAgent
	return &model
}

func (m *FantasyModel) WithProviderOptions(options fantasysdk.ProviderOptions) *FantasyModel {
	model := *m
	model.providerOptions = options
	return &model
}

func (m *FantasyModel) WithStreamCallbacks(callbacks StreamCallbacks) *FantasyModel {
	model := *m
	model.callbacks = callbacks
	return &model
}

func (m *FantasyModel) WithAllowMaxTokens(allow bool) *FantasyModel {
	model := *m
	model.allowMaxTokens = allow
	return &model
}

func (m *FantasyModel) WithRoute(provider, modelID string) *FantasyModel {
	model := *m
	model.routeProvider = provider
	model.routeModel = modelID
	return &model
}

func (m *FantasyModel) WithPrefixBinding(enabled bool) *FantasyModel {
	model := *m
	model.prefixBinding = enabled
	return &model
}

func (m *FantasyModel) WithStreamIdleTimeout(timeout time.Duration) *FantasyModel {
	model := *m
	model.streamIdleTimeout = timeout
	return &model
}

func (m *FantasyModel) CompletePrompt(ctx context.Context, req harness.ModelRequest) (harness.ModelCompleted, error) {
	configured := m
	if req.Prompt.System != "" {
		configured = configured.WithSystemPrompt(req.Prompt.System)
	}
	if req.Prompt.RuntimeReminder != "" {
		configured = configured.WithRuntimeReminder(req.Prompt.RuntimeReminder)
	}
	return configured.Complete(ctx, req.History)
}

func (m *FantasyModel) Complete(ctx context.Context, history []harness.Message) (harness.ModelCompleted, error) {
	prompt, err := m.buildPrompt(history)
	if err != nil {
		return harness.ModelCompleted{}, err
	}
	if len(history) == 0 && m.runtimeReminder == "" {
		return harness.ModelCompleted{}, &fantasysdk.Error{Title: "invalid argument", Message: "prompt can't be empty when there are no messages"}
	}
	switch prompt[len(prompt)-1].Role {
	case fantasysdk.MessageRoleUser, fantasysdk.MessageRoleTool:
	default:
		return harness.ModelCompleted{}, &fantasysdk.Error{Title: "invalid argument", Message: "prompt can't be empty when the last message is not a user or tool message"}
	}
	var toolChoice *fantasysdk.ToolChoice
	if len(m.tools) > 0 {
		toolChoice = new(fantasysdk.ToolChoiceAuto)
	}
	streamCtx := ctx
	var watchdog *streamWatchdog
	if m.streamIdleTimeout > 0 {
		streamCtx, watchdog = startStreamWatchdog(ctx, m.streamIdleTimeout)
		defer watchdog.stop()
	}
	stream, err := m.model.Stream(streamCtx, fantasysdk.Call{
		Prompt:           prompt,
		MaxOutputTokens:  m.maxOutputTokens,
		Temperature:      m.temperature,
		TopP:             m.topP,
		TopK:             m.topK,
		PresencePenalty:  m.presencePenalty,
		FrequencyPenalty: m.frequencyPenalty,
		Tools:            m.tools,
		ToolChoice:       toolChoice,
		UserAgent:        m.userAgent,
		Headers:          cloneHeaders(m.headers),
		ProviderOptions:  m.providerOptions,
	})
	if err != nil {
		if watchdog != nil && watchdog.timedOut.Load() && ctx.Err() == nil {
			return harness.ModelCompleted{}, idleTimeoutError(m.streamIdleTimeout)
		}
		return harness.ModelCompleted{}, NormalizeError(err, time.Now())
	}
	completed, err := readModelStream(ctx, stream, m.callbacks, m.allowMaxTokens, watchdog, m.streamIdleTimeout)
	if err != nil {
		return harness.ModelCompleted{}, err
	}
	m.stampReasoningProvenance(&completed.Message, history)
	return completed, nil
}

func (m *FantasyModel) buildPrompt(history []harness.Message) (fantasysdk.Prompt, error) {
	prompt := make(fantasysdk.Prompt, 0, len(history)+2)
	if m.systemPrompt != "" {
		prompt = append(prompt, fantasysdk.NewSystemMessage(m.systemPrompt))
	}
	var cachedSchemas []harness.ToolSchema
	schemasResolved := false
	resolveSchemas := func() []harness.ToolSchema {
		if !schemasResolved {
			cachedSchemas = toolSchemasFromFantasy(m.tools)
			schemasResolved = true
		}
		return cachedSchemas
	}
	for i, message := range history {
		effective := message
		if assistant, ok := message.(harness.AssistantMessage); ok && len(assistant.Reasoning) > 0 && (m.routeProvider != "" || m.routeModel != "" || m.prefixBinding) {
			assistant.Reasoning = m.filterReplayReasoning(assistant.Reasoning, history[:i], resolveSchemas)
			effective = assistant
		}
		converted, err := fantasyMessages(effective)
		if err != nil {
			return nil, err
		}
		prompt = append(prompt, converted...)
	}
	if m.runtimeReminder != "" {
		prompt = append(prompt, fantasysdk.NewUserMessage(m.runtimeReminder))
	}
	return prompt, nil
}

func (m *FantasyModel) filterReplayReasoning(
	blocks []harness.ReasoningBlock,
	prefix []harness.Message,
	resolveSchemas func() []harness.ToolSchema,
) []harness.ReasoningBlock {
	var currentDigest string
	digestComputed := false
	filtered := make([]harness.ReasoningBlock, 0, len(blocks))
	for _, block := range blocks {
		if (block.Provider != "" || block.Model != "") &&
			(block.Provider != m.routeProvider || block.Model != m.routeModel) {
			continue
		}
		if m.prefixBinding && (block.Signature != "" || block.RedactedData != "") && block.PrefixDigest != "" {
			if !digestComputed {
				currentDigest = llm.ComputePrefixDigest(m.systemPrompt, resolveSchemas(), prefix)
				digestComputed = true
			}
			if block.PrefixDigest != currentDigest {
				continue
			}
		}
		filtered = append(filtered, block)
	}
	return filtered
}

func (m *FantasyModel) stampReasoningProvenance(msg *harness.AssistantMessage, history []harness.Message) {
	if msg == nil || len(msg.Reasoning) == 0 {
		return
	}
	if m.routeProvider == "" && m.routeModel == "" {
		return
	}
	var prefixDigest string
	if m.prefixBinding {
		prefixDigest = llm.ComputePrefixDigest(m.systemPrompt, toolSchemasFromFantasy(m.tools), history)
	}
	for i := range msg.Reasoning {
		msg.Reasoning[i].Provider = m.routeProvider
		msg.Reasoning[i].Model = m.routeModel
		if prefixDigest != "" && (msg.Reasoning[i].Signature != "" || msg.Reasoning[i].RedactedData != "") {
			msg.Reasoning[i].PrefixDigest = prefixDigest
		}
	}
}

func toolSchemasFromFantasy(tools []fantasysdk.Tool) []harness.ToolSchema {
	if len(tools) == 0 {
		return nil
	}
	schemas := make([]harness.ToolSchema, 0, len(tools))
	for _, item := range tools {
		ft, ok := item.(fantasysdk.FunctionTool)
		if !ok {
			continue
		}
		var raw json.RawMessage
		if len(ft.InputSchema) > 0 {
			raw, _ = json.Marshal(ft.InputSchema)
		}
		schemas = append(schemas, harness.ToolSchema{
			Name:        ft.Name,
			Description: ft.Description,
			InputSchema: raw,
		})
	}
	return schemas
}

type streamWatchdog struct {
	timeout  time.Duration
	parent   context.Context
	cancel   context.CancelFunc
	beatCh   chan struct{}
	doneCh   chan struct{}
	exitedCh chan struct{}
	stopOnce sync.Once
	timedOut atomic.Bool
}

func startStreamWatchdog(parent context.Context, timeout time.Duration) (context.Context, *streamWatchdog) {
	streamCtx, cancel := context.WithCancel(parent)
	w := &streamWatchdog{
		timeout:  timeout,
		parent:   parent,
		cancel:   cancel,
		beatCh:   make(chan struct{}, 1),
		doneCh:   make(chan struct{}),
		exitedCh: make(chan struct{}),
	}
	go w.run()
	return streamCtx, w
}

func (w *streamWatchdog) run() {
	defer close(w.exitedCh)
	timer := time.NewTimer(w.timeout)
	defer timer.Stop()
	for {
		select {
		case <-w.doneCh:
			return
		case <-w.beatCh:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(w.timeout)
		case <-timer.C:
			if w.parent.Err() == nil {
				w.timedOut.Store(true)
			}
			w.cancel()
			return
		}
	}
}

func (w *streamWatchdog) beat() {
	select {
	case w.beatCh <- struct{}{}:
	default:
	}
}

func (w *streamWatchdog) stop() {
	w.stopOnce.Do(func() {
		close(w.doneCh)
		w.cancel()
	})
	<-w.exitedCh
}

func idleTimeoutError(timeout time.Duration) *llm.Error {
	return llm.NewError(llm.CodeTimeout, fmt.Sprintf("model stream idle timeout after %s", timeout), context.DeadlineExceeded)
}

func fantasyMessages(message harness.Message) ([]fantasysdk.Message, error) {
	switch value := message.(type) {
	case harness.UserMessage:
		msg, err := fantasyUserMessage(value)
		if err != nil {
			return nil, err
		}
		return []fantasysdk.Message{msg}, nil
	case harness.AssistantMessage:
		parts := make([]fantasysdk.MessagePart, 0, len(value.Reasoning)+len(value.Calls)+1)
		for _, block := range value.Reasoning {
			parts = append(parts, fantasyReasoningPart(block))
		}
		if value.Text != "" {
			parts = append(parts, fantasysdk.TextPart{Text: value.Text})
		}
		for _, call := range value.Calls {
			if call.ID != "" {
				parts = append(parts, fantasysdk.ToolCallPart{
					ToolCallID: string(call.ID), ToolName: call.Name, Input: call.Arguments,
				})
			}
		}
		if len(parts) == 0 {
			return nil, nil
		}
		return []fantasysdk.Message{{Role: fantasysdk.MessageRoleAssistant, Content: parts}}, nil
	case harness.ToolResult:
		return fantasyToolResultMessages(value)
	default:
		return nil, fmt.Errorf("unsupported conversation message %T", message)
	}
}

func fantasyUserMessage(value harness.UserMessage) (fantasysdk.Message, error) {
	if len(value.Blocks) == 0 {
		return fantasysdk.Message{
			Role:    fantasysdk.MessageRoleUser,
			Content: []fantasysdk.MessagePart{fantasysdk.TextPart{Text: value.Text}},
		}, nil
	}
	parts := make([]fantasysdk.MessagePart, 0, len(value.Blocks))
	for _, block := range value.Blocks {
		switch block.Type {
		case "text":
			if block.Text != "" {
				parts = append(parts, fantasysdk.TextPart{Text: block.Text})
			}
		case "image":
			if block.Offloaded {
				parts = append(parts, fantasysdk.TextPart{Text: offloadedImagePlaceholder})
				continue
			}
			if block.Data == "" || block.MediaType == "" {
				continue
			}
			decoded, err := base64.StdEncoding.DecodeString(block.Data)
			if err != nil {
				return fantasysdk.Message{}, fmt.Errorf("decode user image block: %w", err)
			}
			if len(decoded) == 0 {
				continue
			}
			parts = append(parts, fantasysdk.FilePart{
				MediaType: block.MediaType,
				Data:      decoded,
			})
		}
	}
	if len(parts) == 0 {
		parts = append(parts, fantasysdk.TextPart{Text: value.Text})
	}
	return fantasysdk.Message{Role: fantasysdk.MessageRoleUser, Content: parts}, nil
}

func fantasyToolResultMessages(value harness.ToolResult) ([]fantasysdk.Message, error) {
	if value.Failed {
		return []fantasysdk.Message{{
			Role: fantasysdk.MessageRoleTool,
			Content: []fantasysdk.MessagePart{fantasysdk.ToolResultPart{
				ToolCallID: string(value.CallID),
				Output:     fantasysdk.ToolResultOutputContentError{Error: errors.New(value.Text)},
			}},
		}}, nil
	}
	validMedia := make([]harness.ToolMedia, 0, len(value.Media))
	offloadedCount := 0
	for _, item := range value.Media {
		if item.Offloaded {
			offloadedCount++
			continue
		}
		if item.Data != "" && item.MediaType != "" {
			validMedia = append(validMedia, item)
		}
	}
	text := value.Text
	for range offloadedCount {
		if text == "" {
			text = offloadedImagePlaceholder
		} else {
			text += "\n" + offloadedImagePlaceholder
		}
	}
	if len(validMedia) == 0 {
		return []fantasysdk.Message{{
			Role: fantasysdk.MessageRoleTool,
			Content: []fantasysdk.MessagePart{fantasysdk.ToolResultPart{
				ToolCallID: string(value.CallID),
				Output:     fantasysdk.ToolResultOutputContentText{Text: text},
			}},
		}}, nil
	}
	first := validMedia[0]
	result := []fantasysdk.Message{{
		Role: fantasysdk.MessageRoleTool,
		Content: []fantasysdk.MessagePart{fantasysdk.ToolResultPart{
			ToolCallID: string(value.CallID),
			Output: fantasysdk.ToolResultOutputContentMedia{
				Data:      first.Data,
				MediaType: first.MediaType,
				Text:      text,
			},
		}},
	}}
	if len(validMedia) > 1 {
		extraParts := make([]fantasysdk.MessagePart, 0, len(validMedia)-1)
		for _, item := range validMedia[1:] {
			decoded, err := base64.StdEncoding.DecodeString(item.Data)
			if err != nil || len(decoded) == 0 {
				continue
			}
			extraParts = append(extraParts, fantasysdk.FilePart{MediaType: item.MediaType, Data: decoded})
		}
		if len(extraParts) > 0 {
			result = append(result, fantasysdk.Message{Role: fantasysdk.MessageRoleUser, Content: extraParts})
		}
	}
	return result, nil
}

func fantasyUsage(value fantasysdk.Usage) *harness.Usage {
	if value == (fantasysdk.Usage{}) {
		return nil
	}
	return &harness.Usage{
		InputTokens:         value.InputTokens,
		OutputTokens:        value.OutputTokens,
		TotalTokens:         value.TotalTokens,
		CachedInputTokens:   value.CacheReadTokens,
		CacheCreationTokens: value.CacheCreationTokens,
	}
}
