//go:build integration

package db

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func TestHarnessSkillInjectedMessagesAndHiddenResultPostgres(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	codeID := seedClaimCodeSession(t, ctx, database, 1, sessioncontract.CloudHarnessRuntime, "running")
	sessionID := "sesn_claim_1"
	sessionUUID := "53000000-0000-0000-0001-000000000001"
	execClaimTest(t, ctx, database, `UPDATE sessions SET execution_runtime = $1 WHERE uuid = $2`, sessioncontract.CloudHarnessRuntime, sessionUUID)
	execClaimTest(t, ctx, database, `UPDATE code_sessions SET status = 'active' WHERE external_id = $1`, codeID)
	execClaimTest(t, ctx, database, `INSERT INTO session_threads (external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, agent_snapshot, status)
		VALUES ('sthr_harness', $1, $2, $3, $4, '{}', 'running')`, claimTestOrganization, claimTestWorkspace, sessionUUID, sessionID)
	ref := appendHarnessTestInput(t, store, sessionUUID, sessionID, "sevt_harness_skill_input")
	until := time.Now().Add(time.Minute)

	initial, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{}, "initial-hash", until)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelStart, nil, nil); err != nil {
		t.Fatal(err)
	}
	catalogSource := &harness.UserMessageSource{
		Kind:    harness.MessageSourceSkillCatalog,
		Form:    "catalog",
		Entries: []harness.SkillCatalogEntry{{Name: "pdf", Description: "Read PDF"}},
	}
	injected := []harness.MessageWithID{
		{ID: ref.UUID + ":skill-catalog:1234", Message: harness.UserMessage{Text: "<system-reminder>\n<available_skills>\n- `pdf`: Read PDF\n</available_skills>\n</system-reminder>", Source: catalogSource}},
	}
	skillCall := harness.ToolCall{ID: "toolu_skill", Name: sessioncontract.HarnessSkillTool, Arguments: `{"name":"pdf"}`}
	completion := &HarnessModelCompletion{
		Message: harness.NewAssistantMessage([]harness.
			AssistantBlock{harness.
			ToolCallAssistantBlock(skillCall)}),

		Pending:          harness.ToolWork{Calls: []harness.ToolCall{skillCall}},
		UserText:         "Use pdf skill",
		InjectedMessages: injected,
	}
	if _, err := store.RecordHarnessModelEvents(ctx, initial.Lease, initial.CodeSession, HarnessModelEnd, nil, completion); err != nil {
		t.Fatal(err)
	}

	task, _, err := store.HarnessTurnTask(ctx, ref)
	if err != nil || task.Kind != HarnessToolTask {
		t.Fatalf("expected tool task after skill call, got %+v, %v", task, err)
	}
	toolClaim, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{TaskUUID: task.UUID, ToolUUID: task.ToolUUID, Kind: HarnessToolTask}, "tool-hash", until)
	if err != nil {
		t.Fatal(err)
	}
	skillContent := "<skill_content name=\"pdf\">\n<skill_resources>\nBase directory for this skill: /root/.claude/skills/pdf\n</skill_resources>\n\n<skill_instructions>\nRead references/forms.md.\n</skill_instructions>\n</skill_content>"
	storedEvents, err := store.FinishHarnessTool(ctx, sessionID, toolClaim.Lease, task.UUID, sessioncontract.HarnessToolResult{Text: skillContent}, nil)
	if err != nil || len(storedEvents) != 0 {
		t.Fatalf("skill FinishHarnessTool stored public events or failed: %+v, %v", storedEvents, err)
	}

	nextTask, _, err := store.HarnessTurnTask(ctx, ref)
	if err != nil || nextTask.Kind != HarnessModelTask {
		t.Fatalf("expected model continuation after skill tool, got %+v, %v", nextTask, err)
	}
	modelClaim, err := store.ClaimHarnessTurn(ctx, ref, HarnessTurnDelivery{TaskUUID: nextTask.UUID, ToolUUID: task.ToolUUID, Kind: HarnessModelTask}, "next-model-hash", until)
	if err != nil {
		t.Fatal(err)
	}
	history, _, err := store.HarnessConversation(modelClaim.Lease).LoadHistory(ctx, harness.ThreadID(ref.SessionUUID))
	if err != nil || len(history) != 3 {
		t.Fatalf("unexpected history after skill call: %#v, %v", history, err)
	}
	gotUser, ok := history[0].(harness.UserMessage)
	if !ok || gotUser.Text != "Use pdf skill" || gotUser.Source != nil {
		t.Fatalf("unexpected user message: %#v", history[0])
	}
	gotCatalog, ok := history[1].(harness.UserMessage)
	if !ok || !reflect.DeepEqual(gotCatalog.Source, catalogSource) {
		t.Fatalf("unexpected catalog message: %#v", history[1])
	}
	originalPrompt, err := store.HarnessOriginalUserPrompt(ctx, modelClaim.Lease)
	if err != nil || originalPrompt != "Use pdf skill" {
		t.Fatalf("original user prompt = %q, %v", originalPrompt, err)
	}
	tools, err := store.ListHarnessTools(ctx, ref)
	if err != nil || len(tools) != 1 || tools[0].Result == nil || *tools[0].Result != skillContent || json.Valid(tools[0].Arguments) == false {
		t.Fatalf("unexpected harness tool rows: %+v, %v", tools, err)
	}
}
