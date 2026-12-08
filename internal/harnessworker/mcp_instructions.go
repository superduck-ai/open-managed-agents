package harnessworker

import (
	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func prepareMCPInstructionInjections(
	claim db.HarnessTurnClaim,
	history []cloudharness.Message,
	inputs []cloudharness.StepInput,
	current []sessioncontract.HarnessMCPServerInstruction,
) []codesessions.HarnessInjectedMessage {
	previous := visibleMCPInstructions(history)
	message, transitionDigest, changed := codesessions.RenderHarnessMCPInstructionsDelta(previous, current)
	if !changed {
		return nil
	}
	return []codesessions.HarnessInjectedMessage{{
		ID:     skillInjectionBaseID(claim, inputs) + ":mcp-instructions:" + transitionDigest[:12],
		Text:   message.Text,
		Source: message.Source,
	}}
}

func visibleMCPInstructions(history []cloudharness.Message) []cloudharness.MCPInstructionEntry {
	for i := len(history) - 1; i >= 0; i-- {
		user, ok := history[i].(cloudharness.UserMessage)
		if !ok || user.Source == nil || user.Source.Kind != cloudharness.MessageSourceMCPInstructions {
			continue
		}
		return user.Source.MCPServers
	}
	return nil
}
