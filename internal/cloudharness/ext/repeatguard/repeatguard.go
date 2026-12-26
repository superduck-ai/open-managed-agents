package repeatguard

import (
	"context"
	"fmt"

	h "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/promptctx"
)

const ExtensionName = h.MessageSourceRepeatGuard

func New() h.Extension {
	return promptctx.NewPreStepInjectorExtension(ExtensionName, 20, inject)
}

func inject(_ context.Context, req h.PreStepRequest) ([]h.InjectedMessage, error) {
	match := detect(req.History)
	if match == nil {
		return nil, nil
	}
	msg := notice(*match)
	if n := len(req.Inputs); n > 0 && req.Inputs[n-1].DedupID != "" {
		msg.ID = ExtensionName + ":" + req.Inputs[n-1].DedupID
	}
	return []h.InjectedMessage{msg}, nil
}

func notice(match repetition) h.InjectedMessage {
	msg := h.NewUserMessage(reminder(match), nil)
	msg.Source = &h.UserMessageSource{Kind: h.MessageSourceRepeatGuard, Form: h.ContextFormNotice, Name: string(match.call.ID), RepeatLevel: match.level}
	return h.InjectedMessage{ID: ExtensionName + ":" + msg.Source.Name, Message: msg}
}

func reminder(match repetition) string {
	if match.level == h.RepeatSummarize {
		return "Write your final response now, without any further tool calls. Cover the current blocker, what each approach established, and the precise information or decision you need from the user to proceed. Text only."
	}
	if match.level == h.RepeatReplan {
		tools := match.tools
		if len(tools) == 0 {
			tools = []string{match.call.Name}
		}
		prefix := fmt.Sprintf("Repeated calls returned identical results for these tools: %q. Do not repeat the same read-only queries. ", tools)
		return prefix + "State your choice and its factual basis in one sentence before acting. Choose exactly one: (1) Use an untried tool or approach to test a specific unresolved fact. (2) Ask the user for the precise missing information or decision. (3) Conclude from existing evidence or hand off if policy requires it."
	}
	scope := "separate steps this turn"
	if match.turns > 1 {
		scope = "recent turns"
	}
	return fmt.Sprintf("The same %q call returned identical output in %d %s. Reuse the result if still current. If you expect a change or are polling, continue as needed. Otherwise try a different approach.", match.call.Name, threshold, scope)
}
