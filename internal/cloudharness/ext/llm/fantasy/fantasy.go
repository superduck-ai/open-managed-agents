package fantasy

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"time"

	fantasysdk "charm.land/fantasy"
	"charm.land/fantasy/providers/anthropic"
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
	disableToolCalls  bool
	routeProvider     string
	routeModel        string
	prefixBinding     bool
	promptCaching     bool
	firstTokenTimeout time.Duration
	requestTimeout    time.Duration
	streamIdleTimeout time.Duration
}

type StreamCallbacks struct {
	OnTextDelta      fantasysdk.OnTextDeltaFunc
	OnReasoningStart fantasysdk.OnReasoningStartFunc
	OnReasoningDelta fantasysdk.OnReasoningDeltaFunc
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

func (m *FantasyModel) WithDisableToolCalls(disable bool) *FantasyModel {
	model := *m
	model.disableToolCalls = disable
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

func (m *FantasyModel) WithPromptCaching(enabled bool) *FantasyModel {
	model := *m
	model.promptCaching = enabled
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
	if len(prompt) == 0 || (len(history) == 0 && m.runtimeReminder == "") {
		return harness.ModelCompleted{}, &fantasysdk.Error{Title: "invalid argument", Message: "prompt can't be empty when there are no messages"}
	}
	switch prompt[len(prompt)-1].Role {
	case fantasysdk.MessageRoleUser, fantasysdk.MessageRoleTool:
	default:
		return harness.ModelCompleted{}, &fantasysdk.Error{Title: "invalid argument", Message: "prompt can't be empty when the last message is not a user or tool message"}
	}
	var toolChoice *fantasysdk.ToolChoice
	if len(m.tools) > 0 {
		if m.disableToolCalls {
			toolChoice = new(fantasysdk.ToolChoiceNone)
		} else {
			toolChoice = new(fantasysdk.ToolChoiceAuto)
		}
	}
	streamCtx := ctx
	var watchdog *streamWatchdog
	if m.streamIdleTimeout > 0 || m.firstTokenTimeout > 0 || m.requestTimeout > 0 {
		streamCtx, watchdog = startStreamWatchdog(ctx, m.firstTokenTimeout, m.streamIdleTimeout, m.requestTimeout)
		defer watchdog.stop()
	}
	tools := m.tools
	if m.promptCaching {
		tools = withAnthropicToolCacheControl(tools)
	}
	stream, err := m.model.Stream(streamCtx, fantasysdk.Call{
		Prompt:           prompt,
		MaxOutputTokens:  m.maxOutputTokens,
		Temperature:      m.temperature,
		TopP:             m.topP,
		TopK:             m.topK,
		PresencePenalty:  m.presencePenalty,
		FrequencyPenalty: m.frequencyPenalty,
		Tools:            tools,
		ToolChoice:       toolChoice,
		UserAgent:        m.userAgent,
		Headers:          cloneHeaders(m.headers),
		ProviderOptions:  m.providerOptions,
	})
	var completed harness.ModelCompleted
	if err == nil {
		completed, err = readModelStream(streamCtx, stream, m.callbacks, m.allowMaxTokens, watchdog)
	} else {
		err = NormalizeError(err, time.Now())
	}
	if ctx.Err() != nil {
		return harness.ModelCompleted{}, NormalizeError(ctx.Err(), time.Now())
	}
	if streamCtx.Err() != nil {
		return harness.ModelCompleted{}, context.Cause(streamCtx)
	}
	if err != nil {
		return harness.ModelCompleted{}, err
	}
	m.stampMessageProvenance(&completed.Message, history)
	return completed, nil
}

func (m *FantasyModel) buildPrompt(history []harness.Message) (fantasysdk.Prompt, error) {
	prompt := make(fantasysdk.Prompt, 0, len(history)+2)
	if m.systemPrompt != "" {
		sysMsg := fantasysdk.NewSystemMessage(m.systemPrompt)
		if m.promptCaching {
			sysMsg.ProviderOptions = anthropicEphemeralCacheControl()
		}
		prompt = append(prompt, sysMsg)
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
		if assistant, ok := message.(harness.AssistantMessage); ok && (assistant.Interrupted || m.routeProvider != "" || m.routeModel != "" || m.prefixBinding) {
			effective = m.filterReplayAssistant(assistant, history[:i], resolveSchemas)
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
	if m.promptCaching && len(prompt) > 0 && prompt[len(prompt)-1].Role != fantasysdk.MessageRoleSystem {
		prompt[len(prompt)-1].ProviderOptions = anthropicEphemeralCacheControl()
	}
	return prompt, nil
}

func anthropicEphemeralCacheControl() fantasysdk.ProviderOptions {
	return anthropic.NewProviderCacheControlOptions(&anthropic.ProviderCacheControlOptions{
		CacheControl: anthropic.CacheControl{Type: "ephemeral"},
	})
}

func withAnthropicToolCacheControl(tools []fantasysdk.Tool) []fantasysdk.Tool {
	if len(tools) == 0 {
		return tools
	}
	for i := len(tools) - 1; i >= 0; i-- {
		ft, ok := tools[i].(fantasysdk.FunctionTool)
		if !ok {
			continue
		}
		cloned := make([]fantasysdk.Tool, len(tools))
		copy(cloned, tools)
		ft.ProviderOptions = anthropicEphemeralCacheControl()
		cloned[i] = ft
		return cloned
	}
	return tools
}

func (m *FantasyModel) filterReplayAssistant(
	assistant harness.AssistantMessage,
	prefix []harness.Message,
	resolveSchemas func() []harness.ToolSchema,
) harness.AssistantMessage {
	blocks := assistant.ContentBlocks()
	if len(blocks) == 0 {
		return assistant
	}
	var currentDigest string
	digestComputed := false
	filtered := make([]harness.AssistantBlock, 0, len(blocks))
	for _, block := range blocks {
		if block.Type == harness.AssistantBlockTypeReasoning && block.Reasoning != nil {
			if assistant.Interrupted && !hasReplayReasoningCredentials(*block.Reasoning) {
				continue
			}
			if !m.allowReplayReasoning(*block.Reasoning, prefix, resolveSchemas, &currentDigest, &digestComputed) {
				continue
			}
		}
		filtered = append(filtered, block)
	}
	out := harness.NewAssistantMessage(filtered)
	out.Source = assistant.Source
	out.Interrupted = assistant.Interrupted
	return out
}

func hasReplayReasoningCredentials(block harness.ReasoningBlock) bool {
	if block.Signature != "" || block.RedactedData != "" {
		return true
	}
	if block.ResponsesData != nil && (block.ResponsesData.ItemID != "" || block.ResponsesData.EncryptedContent != nil) {
		return true
	}
	return false
}

func (m *FantasyModel) allowReplayReasoning(
	block harness.ReasoningBlock,
	prefix []harness.Message,
	resolveSchemas func() []harness.ToolSchema,
	currentDigest *string,
	digestComputed *bool,
) bool {
	if (block.Provider != "" || block.Model != "") &&
		(block.Provider != m.routeProvider || block.Model != m.routeModel) {
		return false
	}
	if m.prefixBinding && (block.Signature != "" || block.RedactedData != "") && block.PrefixDigest != "" {
		if !*digestComputed {
			*currentDigest = llm.ComputePrefixDigest(m.systemPrompt, resolveSchemas(), prefix)
			*digestComputed = true
		}
		if block.PrefixDigest != *currentDigest {
			return false
		}
	}
	return true
}

func (m *FantasyModel) stampMessageProvenance(msg *harness.AssistantMessage, history []harness.Message) {
	if msg == nil {
		return
	}
	if m.routeProvider == "" && m.routeModel == "" {
		return
	}
	if m.routeProvider != "" && m.routeModel != "" {
		msg.Source = &harness.ModelMessageSource{Kind: harness.MessageSourceModel, Provider: m.routeProvider, Model: m.routeModel}
	}
	var prefixDigest string
	if m.prefixBinding {
		prefixDigest = llm.ComputePrefixDigest(m.systemPrompt, toolSchemasFromFantasy(m.tools), history)
	}
	for i := range msg.Blocks {
		if msg.Blocks[i].Type != harness.AssistantBlockTypeReasoning || msg.Blocks[i].Reasoning == nil {
			continue
		}
		msg.Blocks[i].Reasoning.Provider = m.routeProvider
		msg.Blocks[i].Reasoning.Model = m.routeModel
		if prefixDigest != "" && (msg.Blocks[i].Reasoning.Signature != "" || msg.Blocks[i].Reasoning.RedactedData != "") {
			msg.Blocks[i].Reasoning.PrefixDigest = prefixDigest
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
	mu           sync.Mutex
	ctx          context.Context
	cancel       context.CancelCauseFunc
	stopTotal    context.CancelFunc
	timer        *time.Timer
	deadline     time.Time
	first, idle  time.Duration
	progressOnly bool
}

func modelTimeout(phase string, d time.Duration) error {
	return llm.NewError(llm.CodeTimeout, fmt.Sprintf("model %s timeout after %s", phase, d), context.DeadlineExceeded)
}

func startStreamWatchdog(parent context.Context, first, idle, total time.Duration) (context.Context, *streamWatchdog) {
	w := &streamWatchdog{first: first, idle: idle, progressOnly: first > 0}
	if total > 0 {
		parent, w.stopTotal = context.WithTimeoutCause(parent, total, modelTimeout("request total", total))
	}
	w.ctx, w.cancel = context.WithCancelCause(parent)
	w.mu.Lock()
	w.arm(cmp.Or(first, idle))
	w.mu.Unlock()
	return w.ctx, w
}

func (w *streamWatchdog) arm(d time.Duration) {
	if d <= 0 {
		if w.timer != nil {
			w.timer.Stop()
		}
		w.deadline = time.Time{}
		return
	}
	w.deadline = time.Now().Add(d)
	if w.timer == nil {
		w.timer = time.AfterFunc(d, func() { w.mu.Lock(); defer w.mu.Unlock(); w.checkDeadline() })
	} else {
		w.timer.Reset(d)
	}
}

func (w *streamWatchdog) checkDeadline() {
	if w.ctx.Err() != nil || w.deadline.IsZero() || time.Now().Before(w.deadline) {
		return
	}
	if w.first > 0 {
		w.cancel(modelTimeout("first token", w.first))
	} else {
		w.cancel(modelTimeout("stream idle", w.idle))
	}
}

func (w *streamWatchdog) beat(part fantasysdk.StreamPart) {
	if w.progressOnly && !modelProgress(part) {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.checkDeadline()
	if w.ctx.Err() == nil {
		w.first = 0
		w.arm(w.idle)
	}
}

func modelProgress(part fantasysdk.StreamPart) bool {
	switch part.Type {
	case fantasysdk.StreamPartTypeTextDelta, fantasysdk.StreamPartTypeReasoningStart, fantasysdk.StreamPartTypeReasoningDelta, fantasysdk.StreamPartTypeToolInputDelta:
		return part.Delta != ""
	case fantasysdk.StreamPartTypeToolInputStart, fantasysdk.StreamPartTypeToolCall:
		return part.ToolCallName != "" || part.ToolCallInput != ""
	}
	return false
}

func (w *streamWatchdog) stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.timer != nil {
		w.timer.Stop()
	}
	w.cancel(nil)
	if w.stopTotal != nil {
		w.stopTotal()
	}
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
		blocks := value.ContentBlocks()
		parts := make([]fantasysdk.MessagePart, 0, len(blocks))
		for _, block := range blocks {
			switch block.Type {
			case harness.AssistantBlockTypeReasoning:
				if block.Reasoning != nil {
					parts = append(parts, fantasyReasoningPart(*block.Reasoning))
				}
			case harness.AssistantBlockTypeText:
				if block.Text != "" {
					parts = append(parts, fantasysdk.TextPart{Text: block.Text})
				}
			case harness.AssistantBlockTypeToolCall:
				if block.Call != nil && block.Call.ID != "" {
					parts = append(parts, fantasysdk.ToolCallPart{
						ToolCallID: string(block.Call.ID), ToolName: block.Call.Name, Input: block.Call.Arguments,
					})
				}
			}
		}
		if len(parts) == 0 {
			return nil, nil
		}
		return []fantasysdk.Message{{Role: fantasysdk.MessageRoleAssistant, Content: parts}}, nil
	case harness.ToolResult:
		return fantasyToolResultMessages(value)
	case harness.RequestHeader, harness.UnknownMessage:
		return nil, nil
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
		case "document":
			parts = append(parts, fantasyDocumentPart(block))
		}
	}
	if len(parts) == 0 {
		parts = append(parts, fantasysdk.TextPart{Text: value.Text})
	}
	return fantasysdk.Message{Role: fantasysdk.MessageRoleUser, Content: parts}, nil
}

type inlineDocumentPayload struct {
	Type    string `json:"type"`
	Title   string `json:"title,omitempty"`
	Context string `json:"context,omitempty"`
	Content string `json:"content"`
}

func fantasyDocumentPart(block harness.UserContentBlock) fantasysdk.MessagePart {
	if block.UnavailableReason != "" {
		return fantasysdk.TextPart{Text: fmt.Sprintf("[The user attached a document that is unavailable: %s.]", block.UnavailableReason)}
	}
	if block.MediaType == "text/plain" && block.Data != "" {
		encoded, err := json.Marshal(inlineDocumentPayload{
			Type:    "document",
			Title:   block.Title,
			Context: block.Context,
			Content: block.Data,
		})
		if err == nil {
			return fantasysdk.TextPart{Text: string(encoded)}
		}
		return fantasysdk.TextPart{Text: block.Data}
	}
	if block.SandboxPath != "" {
		meta := make([]string, 0, 4)
		if block.MediaType != "" {
			meta = append(meta, fmt.Sprintf("media_type: %s", block.MediaType))
		}
		if block.Title != "" {
			meta = append(meta, fmt.Sprintf("title: %q", block.Title))
		}
		if block.Context != "" {
			meta = append(meta, fmt.Sprintf("context: %q", block.Context))
		}
		if block.SizeBytes > 0 {
			meta = append(meta, fmt.Sprintf("size: %d bytes", block.SizeBytes))
		}
		header := "Attached document"
		if len(meta) > 0 {
			header = fmt.Sprintf("Attached document (%s)", joinComma(meta))
		}
		return fantasysdk.TextPart{
			Text: fmt.Sprintf("[%s is saved at %s. Use sandbox tools (such as Read or Bash with pypdf/pdftotext) to inspect its contents.]", header, block.SandboxPath),
		}
	}
	return fantasysdk.TextPart{Text: "[The user attached a document that is unavailable.]"}
}

func joinComma(items []string) string {
	out := items[0]
	for _, item := range items[1:] {
		out += ", " + item
	}
	return out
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
