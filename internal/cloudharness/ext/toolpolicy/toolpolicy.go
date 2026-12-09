package toolpolicy

import (
	"context"
	"fmt"
	"unicode/utf8"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

const ToolTimeoutExtensionName = "tool-timeout"

type ToolSpillFunc func(ctx context.Context, exec harness.ToolExecution, text string) (string, error)

type ToolOutputLimitConfig struct {
	MaxBytes int
	MaxRunes int
	Suffix   string
	Spill    ToolSpillFunc
}

type toolOutputLimitExtension struct {
	name     string
	priority int
	config   ToolOutputLimitConfig
}

func NewToolOutputLimitExtension(name string, priority int, cfg ToolOutputLimitConfig) harness.Extension {
	return toolOutputLimitExtension{name: name, priority: priority, config: cfg}
}

func (e toolOutputLimitExtension) Name() string {
	return e.name
}

func (e toolOutputLimitExtension) Register(b *harness.ExtensionBuilder) error {
	if e.config.MaxBytes <= 0 && e.config.MaxRunes <= 0 {
		return fmt.Errorf("%w: tool output limit %q requires max bytes or max runes", harness.ErrInvalidExtension, e.name)
	}
	suffix := e.config.Suffix
	if suffix == "" {
		suffix = "\n[Tool result truncated]"
	}
	b.UseToolPost(e.name, e.priority, func(ctx context.Context, exec harness.ToolExecution, result harness.ToolResult, next harness.PostToolNext) (harness.PostToolDecision, error) {
		decision, err := next(ctx, exec, result)
		if err != nil {
			return decision, err
		}
		text := decision.Result.Text
		if !exceedsToolOutputLimit(text, e.config.MaxBytes, e.config.MaxRunes) {
			return decision, nil
		}
		if e.config.Spill != nil {
			spilled, spillErr := e.config.Spill(ctx, exec, text)
			if spillErr == nil {
				decision.Result.Text = spilled
				return decision, nil
			}
		}
		decision.Result.Text = TruncateToolOutput(text, e.config.MaxBytes, e.config.MaxRunes, suffix)
		return decision, nil
	})
	return nil
}

func exceedsToolOutputLimit(value string, maxBytes, maxRunes int) bool {
	if maxBytes > 0 && len(value) > maxBytes {
		return true
	}
	return maxRunes > 0 && utf8.RuneCountInString(value) > maxRunes
}

func TruncateToolOutput(value string, maxBytes, maxRunes int, suffix string) string {
	if !exceedsToolOutputLimit(value, maxBytes, maxRunes) {
		return value
	}
	if maxBytes > 0 {
		limit := maxBytes - len(suffix)
		if limit < 0 {
			limit = 0
		}
		if len(value) > limit {
			end := limit
			for end > 0 && !utf8.RuneStart(value[end]) {
				end--
			}
			value = value[:end]
		}
	}
	if maxRunes > 0 {
		suffixRunes := utf8.RuneCountInString(suffix)
		limit := maxRunes - suffixRunes
		if limit < 0 {
			limit = 0
		}
		if utf8.RuneCountInString(value) > limit {
			runes := 0
			cut := 0
			for index := range value {
				if runes == limit {
					cut = index
					break
				}
				runes++
			}
			value = value[:cut]
		}
	}
	return value + suffix
}

type toolTimeoutExtension struct {
	priority int
}

func NewToolTimeoutExtension() harness.Extension {
	return toolTimeoutExtension{priority: 100}
}

func (toolTimeoutExtension) Name() string {
	return ToolTimeoutExtensionName
}

func (e toolTimeoutExtension) Register(b *harness.ExtensionBuilder) error {
	b.UseToolExecute(ToolTimeoutExtensionName, e.priority, func(ctx context.Context, exec harness.ToolExecution, next harness.ToolExecuteNext) (harness.ToolResult, error) {
		if exec.Definition == nil || exec.Definition.Timeout <= 0 {
			return next(ctx, exec)
		}
		timeoutCtx, cancel := context.WithTimeout(ctx, exec.Definition.Timeout)
		defer cancel()
		return next(timeoutCtx, exec)
	})
	return nil
}
