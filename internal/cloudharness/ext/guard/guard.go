package guard

import (
	"context"
	"fmt"
	"sync"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
)

const RepeatToolReminderExtensionName = "repeat-tool-reminder"

type ToolApprovalEvaluator func(ctx context.Context, exec harness.ToolExecution) (harness.PreToolDecision, error)

type toolApprovalExtension struct {
	name     string
	priority int
	eval     ToolApprovalEvaluator
}

func NewToolApprovalExtension(name string, priority int, eval ToolApprovalEvaluator) harness.Extension {
	return toolApprovalExtension{name: name, priority: priority, eval: eval}
}

func (e toolApprovalExtension) Name() string {
	return e.name
}

func (e toolApprovalExtension) Register(b *harness.ExtensionBuilder) error {
	if e.eval == nil {
		return fmt.Errorf("%w: tool approval extension %q requires an evaluator", harness.ErrInvalidExtension, e.name)
	}
	b.UseToolPre(e.name, e.priority, func(ctx context.Context, exec harness.ToolExecution, next harness.PreToolNext) (harness.PreToolDecision, error) {
		decision, err := e.eval(ctx, exec)
		if err != nil {
			return harness.PreToolDecision{}, err
		}
		if decision.Kind != harness.PreToolAllow {
			return decision, nil
		}
		return next(ctx, exec)
	})
	return nil
}

type repeatCallState struct {
	signature string
	count     int
}

type repeatToolReminderExtension struct {
	threshold int
	reminder  string
	priority  int
	mu        sync.Mutex
	byThread  map[harness.ThreadID]repeatCallState
}

func NewRepeatToolReminderExtension(threshold int, reminder string) harness.Extension {
	return &repeatToolReminderExtension{
		threshold: threshold,
		reminder:  reminder,
		priority:  500,
		byThread:  make(map[harness.ThreadID]repeatCallState),
	}
}

func (*repeatToolReminderExtension) Name() string {
	return RepeatToolReminderExtensionName
}

func (e *repeatToolReminderExtension) Register(b *harness.ExtensionBuilder) error {
	if e.threshold < 2 {
		return fmt.Errorf("%w: repeat tool reminder threshold must be at least 2", harness.ErrInvalidExtension)
	}
	reminderText := e.reminder
	if reminderText == "" {
		reminderText = "You have repeated the same tool call with identical arguments multiple times. Re-evaluate your approach before calling it again."
	}
	b.UseToolPost(RepeatToolReminderExtensionName, e.priority, func(ctx context.Context, exec harness.ToolExecution, result harness.ToolResult, next harness.PostToolNext) (harness.PostToolDecision, error) {
		decision, err := next(ctx, exec, result)
		if err != nil {
			return decision, err
		}
		sig := exec.Call.Name + "\x00" + exec.Call.Arguments
		e.mu.Lock()
		state := e.byThread[exec.ThreadID]
		if state.signature == sig {
			state.count++
		} else {
			state = repeatCallState{signature: sig, count: 1}
		}
		e.byThread[exec.ThreadID] = state
		repeated := state.count >= e.threshold
		e.mu.Unlock()
		if repeated {
			decision.AdditionalContexts = append(decision.AdditionalContexts, harness.UserMessage{Text: reminderText})
		}
		return decision, nil
	})
	return nil
}

type turnStoppingExtension struct {
	name     string
	priority int
	hook     harness.TurnStoppingHook
}

func NewTurnStoppingExtension(name string, priority int, hook harness.TurnStoppingHook) harness.Extension {
	return turnStoppingExtension{
		name:     name,
		priority: priority,
		hook:     hook,
	}
}

func (e turnStoppingExtension) Name() string {
	return e.name
}

func (e turnStoppingExtension) Register(b *harness.ExtensionBuilder) error {
	if e.hook == nil {
		return fmt.Errorf("%w: turn-stopping hook %q requires a handler", harness.ErrInvalidExtension, e.name)
	}
	b.UseTurnStopping(e.name, e.priority, e.hook)
	return nil
}
