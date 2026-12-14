package timecontext

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"time"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

const (
	ExtensionName          = "time-context"
	OMAExtensionName       = "oma-time-context"
	SnapshotForm           = "snapshot"
	DefaultTimeZone        = "Asia/Shanghai"
	DefaultRefreshInterval = 10 * time.Minute

	defaultNativePriority  = 50
	defaultWrapperPriority = 40
)

type StepMetadata struct {
	Turn                int
	Step                int
	Now                 *time.Time
	PreviousMessageTime *time.Time
	MessageID           string
}

type Config struct {
	TimeZone        string
	RefreshInterval *time.Duration
	Priority        int
	Now             func() time.Time
	ResolveStep     func(ctx context.Context, req harness.PreStepRequest) StepMetadata
}

func RenderText(
	now time.Time,
	turn int,
	step int,
	previous *time.Time,
	loc *time.Location,
	timeZone string,
) string {
	if turn <= 0 {
		turn = 1
	}
	if step <= 0 {
		step = 1
	}
	elapsed := "unavailable"
	if previous != nil {
		elapsed = FormatDuration(now.Sub(*previous))
	}
	baseline := "step context"
	if step == 1 {
		baseline = "model-visible message"
	}
	if timeZone == "" {
		timeZone = DefaultTimeZone
	}
	return fmt.Sprintf(
		"Time sampled while preparing turn %d, step %d: %s\nTime zone: %s. Interpret otherwise-unqualified dates and times in this zone.\nElapsed since the preceding %s: %s.",
		turn,
		step,
		FormatTimestamp(now, loc, timeZone),
		timeZone,
		baseline,
		elapsed,
	)
}

func WrapReminder(text string) string {
	return "\n\n<system-reminder>\n" +
		"Runtime time context, separate from the user's message. " +
		"Use when relevant; exclude from text the user asks you to copy or transform.\n\n" +
		text + "\n</system-reminder>\n\n"
}

func FormatOMAMessage(message harness.UserMessage) harness.UserMessage {
	source := message.Source
	if source == nil || source.Kind != harness.MessageSourceTimeContext || source.Form != SnapshotForm {
		return message
	}
	out := message
	if out.Text != "" {
		out.Text = WrapReminder(out.Text)
	}
	if len(message.Blocks) > 0 {
		blocks := slices.Clone(message.Blocks)
		for i, block := range blocks {
			if block.Type == "text" {
				block.Text = WrapReminder(block.Text)
				blocks[i] = block
			}
		}
		out.Blocks = blocks
	}
	copiedSource := *source
	if len(source.Sections) > 0 {
		sections := slices.Clone(source.Sections)
		for i, section := range sections {
			section.Text = WrapReminder(section.Text)
			sections[i] = section
		}
		copiedSource.Sections = sections
	}
	out.Source = &copiedSource
	return out
}

type nativeExtension struct {
	config Config
}

func New(cfg Config) harness.Extension {
	return nativeExtension{config: cfg}
}

func (nativeExtension) Name() string {
	return ExtensionName
}

func (e nativeExtension) Register(b *harness.ExtensionBuilder) error {
	return registerNative(b, e.config)
}

func registerNative(b *harness.ExtensionBuilder, cfg Config) error {
	refreshInterval := DefaultRefreshInterval
	if cfg.RefreshInterval != nil {
		refreshInterval = *cfg.RefreshInterval
	}
	if refreshInterval < 0 {
		return fmt.Errorf("%w: refreshInterval must be non-negative, got %v", ErrInvalidConfig, refreshInterval)
	}
	loc, zone, err := LoadTimeZone(cfg.TimeZone)
	if err != nil {
		return err
	}
	clock := cfg.Now
	if clock == nil {
		clock = time.Now
	}
	priority := cfg.Priority
	if priority == 0 {
		priority = defaultNativePriority
	}
	buildSnapshot := func(ctx context.Context, req harness.PreStepRequest, attempt int) *harness.InjectedMessage {
		var meta StepMetadata
		if cfg.ResolveStep != nil {
			meta = cfg.ResolveStep(ctx, req)
		}
		now := clock()
		if meta.Now != nil && !meta.Now.IsZero() {
			now = *meta.Now
		}
		nowMs := now.UnixMilli()
		lastSampledAtMs, hasLast := latestTimeContextSampledAtMs(req.History)
		if refreshInterval > 0 && hasLast && nowMs-lastSampledAtMs < refreshInterval.Milliseconds() {
			return nil
		}
		if meta.Turn <= 0 {
			meta.Turn = inferTurnCount(req.History, req.Inputs)
		}
		if meta.Step <= 0 {
			meta.Step = inferStepCount(req.History, req.Inputs)
		}
		var previous *time.Time
		if meta.Step == 1 {
			previous = meta.PreviousMessageTime
		} else if lastTurnMs, hasTurnLast := latestTurnTimeContextSampledAtMs(req.History); hasTurnLast {
			ts := time.UnixMilli(lastTurnMs)
			previous = &ts
		} else {
			previous = meta.PreviousMessageTime
		}
		text := RenderText(now, meta.Turn, meta.Step, previous, loc, zone)
		msgID := meta.MessageID
		if msgID == "" {
			msgID = defaultInjectedID(req.Inputs, nowMs)
		}
		if attempt > 0 {
			msgID = msgID + ":r" + strconv.Itoa(attempt)
		}
		return &harness.InjectedMessage{
			ID: msgID,
			Message: harness.UserMessage{
				Text: text,
				Source: &harness.UserMessageSource{
					Kind:        harness.MessageSourceTimeContext,
					Form:        SnapshotForm,
					SampledAtMs: nowMs,
					Sections: []harness.ContextSection{{
						Name: ExtensionName,
						Text: text,
					}},
				},
			},
		}
	}
	b.UsePreStep(ExtensionName, priority, func(ctx context.Context, req harness.PreStepRequest, next harness.PreStepNext) (harness.PreStepDecision, error) {
		decision, err := next(ctx, req)
		if err != nil || decision.Reject || ctx.Err() != nil {
			return decision, err
		}
		if injected := buildSnapshot(ctx, req, 0); injected != nil {
			decision.InjectedMessages = append(slices.Clone(decision.InjectedMessages), *injected)
		}
		return decision, nil
	})
	b.UseRetryContext(ExtensionName, priority, func(ctx context.Context, req harness.RetryContextRequest, next harness.RetryContextNext) (harness.RetryContextDecision, error) {
		decision, err := next(ctx, req)
		if err != nil || ctx.Err() != nil {
			return decision, err
		}
		preReq := harness.PreStepRequest{
			ThreadID:                 req.ThreadID,
			Provider:                 req.Provider,
			ModelID:                  req.ModelID,
			APIBackend:               req.APIBackend,
			Effort:                   req.Effort,
			ContextWindow:            req.ContextWindow,
			ReservedCompletionTokens: req.ReservedCompletionTokens,
			Tools:                    req.Tools,
			Inputs:                   req.Inputs,
			History:                  req.History,
			Prompt:                   decision.Prompt,
			RefreshContexts:          req.RefreshContexts,
		}
		if injected := buildSnapshot(ctx, preReq, req.Attempt); injected != nil {
			decision.InjectedMessages = append(slices.Clone(decision.InjectedMessages), *injected)
		}
		return decision, nil
	})
	return nil
}

type omaWrapperExtension struct {
	priority int
}

func NewOMAWrapper(priority int) harness.Extension {
	return omaWrapperExtension{priority: priority}
}

func (omaWrapperExtension) Name() string {
	return OMAExtensionName + "-wrapper"
}

func (e omaWrapperExtension) Register(b *harness.ExtensionBuilder) error {
	priority := e.priority
	if priority == 0 {
		priority = defaultWrapperPriority
	}
	registerOMAWrapper(b, priority)
	return nil
}

func wrapInjectedTimeMessages(messages []harness.InjectedMessage) []harness.InjectedMessage {
	if len(messages) == 0 {
		return messages
	}
	wrapped := slices.Clone(messages)
	for i, item := range wrapped {
		wrapped[i].Message = FormatOMAMessage(item.Message)
	}
	return wrapped
}

func registerOMAWrapper(b *harness.ExtensionBuilder, priority int) {
	b.UsePreStep(OMAExtensionName, priority, func(ctx context.Context, req harness.PreStepRequest, next harness.PreStepNext) (harness.PreStepDecision, error) {
		decision, err := next(ctx, req)
		if err != nil || decision.Reject || ctx.Err() != nil {
			return decision, err
		}
		decision.InjectedMessages = wrapInjectedTimeMessages(decision.InjectedMessages)
		return decision, nil
	})
	b.UseRetryContext(OMAExtensionName, priority, func(ctx context.Context, req harness.RetryContextRequest, next harness.RetryContextNext) (harness.RetryContextDecision, error) {
		decision, err := next(ctx, req)
		if err != nil || ctx.Err() != nil {
			return decision, err
		}
		decision.InjectedMessages = wrapInjectedTimeMessages(decision.InjectedMessages)
		return decision, nil
	})
}

type omaExtension struct {
	config Config
}

func NewOMAExtension(cfg Config) harness.Extension {
	return omaExtension{config: cfg}
}

func (omaExtension) Name() string {
	return OMAExtensionName
}

func (e omaExtension) Register(b *harness.ExtensionBuilder) error {
	nativePriority := e.config.Priority
	if nativePriority == 0 {
		nativePriority = defaultNativePriority
	}
	cfg := e.config
	cfg.Priority = nativePriority
	if err := registerNative(b, cfg); err != nil {
		return err
	}
	registerOMAWrapper(b, nativePriority-10)
	return nil
}

func latestTimeContextSampledAtMs(history []harness.Message) (int64, bool) {
	for i := len(history) - 1; i >= 0; i-- {
		user, ok := history[i].(harness.UserMessage)
		if !ok || user.Source == nil {
			continue
		}
		if user.Source.Kind == harness.MessageSourceCompactionCheckpoint {
			return 0, false
		}
		if user.Source.Kind != harness.MessageSourceTimeContext || user.Source.SampledAtMs <= 0 {
			continue
		}
		return user.Source.SampledAtMs, true
	}
	return 0, false
}

func latestTurnTimeContextSampledAtMs(history []harness.Message) (int64, bool) {
	for i := len(history) - 1; i >= 0; i-- {
		switch msg := history[i].(type) {
		case harness.AssistantMessage:
			if len(msg.ToolCalls()) == 0 {
				return 0, false
			}
		case harness.UserMessage:
			if msg.Source == nil {
				continue
			}
			if msg.Source.Kind == harness.MessageSourceCompactionCheckpoint {
				return 0, false
			}
			if msg.Source.Kind == harness.MessageSourceTimeContext && msg.Source.SampledAtMs > 0 {
				return msg.Source.SampledAtMs, true
			}
		}
	}
	return 0, false
}

func inferTurnCount(history []harness.Message, inputs []harness.StepInput) int {
	turns := 0
	for _, msg := range history {
		if assistant, ok := msg.(harness.AssistantMessage); ok && len(assistant.ToolCalls()) == 0 {
			turns++
		}
	}
	if turns == 0 {
		return 1
	}
	for _, input := range inputs {
		if _, isTool := input.Message.Content.(harness.ToolResult); isTool {
			return turns
		}
	}
	return turns + 1
}

func inferStepCount(history []harness.Message, inputs []harness.StepInput) int {
	isToolContinuation := false
	for _, input := range inputs {
		if _, isTool := input.Message.Content.(harness.ToolResult); isTool {
			isToolContinuation = true
			break
		}
	}
	if !isToolContinuation {
		return 1
	}
	steps := 1
	for i := len(history) - 1; i >= 0; i-- {
		assistant, ok := history[i].(harness.AssistantMessage)
		if !ok {
			continue
		}
		if len(assistant.ToolCalls()) == 0 {
			break
		}
		steps++
	}
	return steps
}

func defaultInjectedID(inputs []harness.StepInput, nowMs int64) string {
	if len(inputs) > 0 && inputs[0].DedupID != "" {
		return inputs[0].DedupID + ":time-context"
	}
	return "time-context:" + strconv.FormatInt(nowMs, 10)
}
