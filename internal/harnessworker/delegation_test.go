package harnessworker

import (
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestDelegationRejectsUnboundDelivery(t *testing.T) {
	claim := db.HarnessTurnClaim{Lease: db.HarnessTurnLease{Ref: db.HarnessTurnRef{UUID: "tool", SessionUUID: "session", ThreadUUID: "child"}}, InputEventUUID: "tool", Subagent: &db.SessionThread{UUID: "child"}}
	delivery := deliveryEnvelope{Kind: userInputKind, Turn: claim.Lease.Ref, Input: &textInput{GroupID: "child", Text: "unverified"}}
	if inputs, err := (&Worker{}).modelInputs(t.Context(), claim, delivery); err == nil {
		t.Fatalf("unbound input accepted: %+v", inputs)
	}
}

func TestDelegationInputsFromClaim(t *testing.T) {
	ref := db.HarnessTurnRef{UUID: "tool", SessionUUID: "session", ThreadUUID: "child"}
	claim := db.HarnessTurnClaim{Lease: db.HarnessTurnLease{Ref: ref}, InputEventUUID: ref.UUID, ParentTurnUUID: "parent-turn", DelegationPrompt: "  inspect\n", Subagent: &db.SessionThread{UUID: "child", SessionUUID: "session"}}
	delivery := deliveryEnvelope{Kind: userInputKind, Turn: ref, Input: &textInput{GroupID: "child", Text: "old delivery"}}
	for _, mutate := range []func(*db.HarnessTurnClaim){
		func(c *db.HarnessTurnClaim) { c.InputEventUUID = "other" },
		func(c *db.HarnessTurnClaim) { c.Lease.Ref.ThreadUUID = "sibling" },
		func(c *db.HarnessTurnClaim) { c.Lease.Ref.SessionUUID = "other" },
		func(c *db.HarnessTurnClaim) { c.Task.Kind = db.HarnessCompactionContinueTask },
	} {
		bad := claim
		mutate(&bad)
		if _, err := (&Worker{}).modelInputs(t.Context(), bad, delivery); err == nil {
			t.Fatal("accepted mismatched delegation")
		}
	}
	for _, tc := range []struct {
		task     db.HarnessTask
		delivery deliveryEnvelope
		id, text string
	}{
		{db.HarnessTask{}, delivery, "tool", claim.DelegationPrompt},
		{db.HarnessTask{}, deliveryEnvelope{Kind: turnRecoveryKind}, "tool", claim.DelegationPrompt},
		{db.HarnessTask{Kind: db.HarnessCompactionContinueTask, UUID: "task"}, delivery, "task:continue", cloudharness.CompactionContinuationPrompt(claim.DelegationPrompt)},
	} {
		claim.Task = tc.task
		inputs, err := (&Worker{}).modelInputs(t.Context(), claim, tc.delivery)
		if err != nil || len(inputs) != 1 || inputs[0].DedupID != tc.id || inputs[0].Message.GroupID != "child" || inputs[0].Message.Content.(cloudharness.UserMessage).Text != tc.text {
			t.Fatalf("inputs=%+v err=%v", inputs, err)
		}
		msg := inputs[0].Message.Content.(cloudharness.UserMessage)
		if tc.task.Kind == "" && (msg.IsHuman() || !msg.IsTurnPrompt() || msg.Source.Kind != "agent-message" || msg.Source.Form != "relay" || msg.Source.SenderSessionID != "session") {
			t.Fatalf("delegation source=%+v", msg.Source)
		}
		if tc.task.Kind == db.HarnessCompactionContinueTask && msg.SourceKind() != cloudharness.MessageSourceCompactionContinuation {
			t.Fatalf("continuation source=%+v", msg.Source)
		}

	}
}
