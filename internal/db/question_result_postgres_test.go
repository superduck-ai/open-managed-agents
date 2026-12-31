//go:build integration

package db

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

func seedQuestionResultEvent(
	t *testing.T,
	ctx context.Context,
	database *sql.DB,
	uuidVal, externalID, sessionUUID, sessionExternalID, threadUUID, threadExternalID, eventType, payload string,
	toolUseID *string,
	blobUUID *string,
	processedAt *time.Time,
) {
	t.Helper()
	if _, err := database.ExecContext(ctx, `
		insert into session_events (
			uuid, external_id, organization_uuid, workspace_uuid,
			session_uuid, session_external_id, thread_uuid, thread_external_id,
			event_type, payload, payload_blob_uuid, tool_use_id, processed_at
		) values ($1, $2, $3, $4, $5, $6, $7, $8, $9, CAST($10 AS jsonb), $11, $12, $13)`,
		uuidVal, externalID, claimTestOrganization, claimTestWorkspace,
		sessionUUID, sessionExternalID, threadUUID, threadExternalID,
		eventType, payload, blobUUID, toolUseID, processedAt,
	); err != nil {
		t.Fatalf("seed event %s: %v", externalID, err)
	}
}

func TestQuestionResultPostgres(t *testing.T) {
	ctx, database, store := newCodeSessionClaimTestStore(t)
	codeID := seedClaimCodeSession(t, ctx, database, 1, "claim", "idle")
	sessionUUID := "53000000-0000-0000-0001-000000000001"
	sessionExternalID := "sesn_claim_1"
	primaryUUID := "53000000-0000-0000-0002-000000000001"
	childUUID := "53000000-0000-0000-0002-000000000002"
	primaryID := "sthr_primary_1"
	childID := "sthr_child_1"
	execClaimTest(t, ctx, database, `
		insert into session_threads (uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, agent_snapshot, status)
		values ($1, $2, $3, $4, $5, $6, '{}', 'idle')`,
		primaryUUID, primaryID, claimTestOrganization, claimTestWorkspace, sessionUUID, sessionExternalID,
	)
	execClaimTest(t, ctx, database, `
		insert into session_threads (uuid, external_id, organization_uuid, workspace_uuid, session_uuid, session_external_id, parent_thread_uuid, parent_thread_external_id, agent_snapshot, status)
		values ($1, $2, $3, $4, $5, $6, $7, $8, '{}', 'idle')`,
		childUUID, childID, claimTestOrganization, claimTestWorkspace, sessionUUID, sessionExternalID, primaryUUID, primaryID,
	)

	anchorID := "sevt_ask_anchor_1"
	if _, err := store.GetCodeSessionQuestionResultState(ctx, claimTestOrganization, claimTestWorkspace, codeID, sessionExternalID, 99, anchorID); !errors.Is(err, ErrWorkerEpochMismatch) {
		t.Fatalf("wrong epoch err = %v", err)
	}
	if _, err := store.GetCodeSessionQuestionResultState(ctx, claimTestOrganization, claimTestWorkspace, codeID, "sesn_other", 1, anchorID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("wrong session err = %v", err)
	}
	missing, err := store.GetCodeSessionQuestionResultState(ctx, claimTestOrganization, claimTestWorkspace, codeID, sessionExternalID, 1, anchorID)
	if err != nil || missing.Anchor != nil || missing.Answer != nil || missing.InterruptedAfterAnchor {
		t.Fatalf("missing anchor state = %+v err=%v", missing, err)
	}

	toolRef := anchorID
	seedQuestionResultEvent(t, ctx, database, "53000000-0000-0000-0003-000000000001", "sevt_early_answer", sessionUUID, sessionExternalID, primaryUUID, primaryID, "user.custom_tool_result", `{"custom_tool_use_id":"sevt_ask_anchor_1","content":[{"type":"text","text":"stale"}]}`, &toolRef, nil, nil)
	seedQuestionResultEvent(t, ctx, database, "53000000-0000-0000-0003-000000000002", anchorID, sessionUUID, sessionExternalID, primaryUUID, primaryID, "agent.custom_tool_use", `{"id":"sevt_ask_anchor_1","type":"agent.custom_tool_use","name":"AskUserQuestion"}`, &toolRef, nil, nil)
	seedQuestionResultEvent(t, ctx, database, "53000000-0000-0000-0003-000000000003", "sevt_child_interrupt", sessionUUID, sessionExternalID, childUUID, childID, "user.interrupt", `{"type":"user.interrupt","session_thread_id":"sthr_child_1"}`, nil, nil, nil)

	pendingState, err := store.GetCodeSessionQuestionResultState(ctx, claimTestOrganization, claimTestWorkspace, codeID, sessionExternalID, 1, anchorID)
	if err != nil || pendingState.Anchor == nil || pendingState.Answer != nil || pendingState.InterruptedAfterAnchor {
		t.Fatalf("pending state = %+v err=%v", pendingState, err)
	}

	blobUUID := "53000000-0000-0000-0004-000000000001"
	seedQuestionResultEvent(t, ctx, database, "53000000-0000-0000-0003-000000000004", "sevt_answer_1", sessionUUID, sessionExternalID, primaryUUID, primaryID, "user.custom_tool_result", `{"summary":true}`, &toolRef, &blobUUID, nil)
	now := time.Now().UTC()
	seedQuestionResultEvent(t, ctx, database, "53000000-0000-0000-0003-000000000005", "sevt_answer_2", sessionUUID, sessionExternalID, primaryUUID, primaryID, "user.custom_tool_result", `{"content":[{"type":"text","text":"second"}]}`, &toolRef, nil, &now)
	seedQuestionResultEvent(t, ctx, database, "53000000-0000-0000-0003-000000000006", "sevt_next_msg", sessionUUID, sessionExternalID, primaryUUID, primaryID, "user.message", `{"type":"user.message"}`, nil, nil, nil)
	seedQuestionResultEvent(t, ctx, database, "53000000-0000-0000-0003-000000000007", "sevt_later_interrupt", sessionUUID, sessionExternalID, primaryUUID, primaryID, "user.interrupt", `{"type":"user.interrupt"}`, nil, nil, nil)

	answeredState, err := store.GetCodeSessionQuestionResultState(ctx, claimTestOrganization, claimTestWorkspace, codeID, sessionExternalID, 1, anchorID)
	if err != nil || answeredState.Answer == nil || answeredState.Answer.ExternalID != "sevt_answer_1" || answeredState.Answer.PayloadBlobUUID == nil || *answeredState.Answer.PayloadBlobUUID != blobUUID || answeredState.InterruptedAfterAnchor {
		t.Fatalf("answered state = %+v err=%v", answeredState, err)
	}

	anchor2 := "sevt_ask_anchor_2"
	toolRef2 := anchor2
	seedQuestionResultEvent(t, ctx, database, "53000000-0000-0000-0003-000000000008", anchor2, sessionUUID, sessionExternalID, primaryUUID, primaryID, "agent.custom_tool_use", `{"id":"sevt_ask_anchor_2","type":"agent.custom_tool_use","name":"AskUserQuestion"}`, &toolRef2, nil, nil)
	seedQuestionResultEvent(t, ctx, database, "53000000-0000-0000-0003-000000000009", "sevt_answer_window_int", sessionUUID, sessionExternalID, primaryUUID, primaryID, "user.custom_tool_result", `{"content":[{"type":"text","text":"ok"}]}`, &toolRef2, nil, nil)
	seedQuestionResultEvent(t, ctx, database, "53000000-0000-0000-0003-000000000010", "sevt_window_interrupt", sessionUUID, sessionExternalID, primaryUUID, primaryID, "user.interrupt", `{"type":"user.interrupt"}`, nil, nil, nil)

	interruptedState, err := store.GetCodeSessionQuestionResultState(ctx, claimTestOrganization, claimTestWorkspace, codeID, sessionExternalID, 1, anchor2)
	if err != nil || interruptedState.Answer == nil || !interruptedState.InterruptedAfterAnchor {
		t.Fatalf("interrupted state = %+v err=%v", interruptedState, err)
	}
}
