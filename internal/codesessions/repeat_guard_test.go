package codesessions

import (
	"errors"
	"fmt"
	"testing"

	h "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness/ext/repeatguard"
)

func TestRepeatGuardCommitContract(t *testing.T) {
	p, err := h.NewExtensionBuilder().Use(repeatguard.New()).Build()
	if err != nil {
		t.Fatal(err)
	}
	var history []h.Message
	for i := 1; i <= 3; i++ {
		id := h.ToolCallID(fmt.Sprint(i))
		block := h.ToolCallAssistantBlock(h.ToolCall{ID: id, Name: "query", Arguments: "{}"})
		history = append(history, h.NewUserMessage("continue", nil), h.AssistantMessage{Blocks: []h.AssistantBlock{block}}, h.ToolResult{CallID: id, Text: "result"})
	}
	d, err := p.RunPreStep(t.Context(), h.PreStepRequest{History: history})
	if err != nil || len(d.InjectedMessages) != 1 {
		t.Fatalf("injections=%d err=%v", len(d.InjectedMessages), err)
	}
	msg := d.InjectedMessages[0]
	for _, src := range []h.UserMessageSource{
		{Kind: h.MessageSourceRuntimeContext, Form: h.ContextFormNotice, Name: "3"},
		{Kind: h.MessageSourceRepeatGuard, Form: h.ContextFormNotice},
		{Kind: h.MessageSourceRepeatGuard, Name: "3", Form: h.ContextFormNotice, RepeatLevel: h.RepeatSummarize + 1},
		{Kind: h.MessageSourceRepeatGuard, Name: "3", Form: h.ContextFormSnapshot},
		{Kind: h.MessageSourceRepeatGuard, Name: "3", Form: h.ContextFormNotice, Update: true},
	} {
		bad := msg.Message
		bad.Source = &src
		if err := validateHarnessInjectedMessages([]h.MessageWithID{{ID: msg.ID, Message: bad}}); !errors.Is(err, ErrProtocol) {
			t.Fatalf("invalid notice %+v: %v", src, err)
		}
	}
	for _, level := range []h.RepeatLevel{0, h.RepeatReuse, h.RepeatReplan, h.RepeatSummarize} {
		msg.Message.Source.RepeatLevel = level
		if err := validateHarnessInjectedMessages([]h.MessageWithID{{ID: msg.ID, Message: msg.Message}}); err != nil {
			t.Fatal(err)
		}
	}
}
