package db

import (
	"slices"
	"testing"
	"time"

	"github.com/superduck-ai/yourbatis"
)

func TestReplayedSessionInputsOnlyDispatchUnprocessedEvents(t *testing.T) {
	processed := time.Now()
	changes := SessionEventChanges{
		Replayed: true,
		Events: []SessionEvent{
			{ExternalID: "processed", EventType: "user.message", ProcessedAt: processed},
			{ExternalID: "exhausted", EventType: "user.message", ClaimExhausted: true},
			{ExternalID: "canceled", EventType: "user.message", TurnCanceled: true},
			{ExternalID: "pending", EventType: "user.message"},
			{ExternalID: "settled", EventType: "user.interrupt"},
			{ExternalID: "control", EventType: "user.custom_tool_result", ProcessedAt: processed},
		},
		SettledInputEventIDs: []string{"settled"},
	}
	queued := changes.WorkerInputEvents()
	if len(queued) != 2 || queued[0].ExternalID != "pending" || queued[1].ExternalID != "control" || len(changes.Events) != 6 {
		t.Fatalf("unexpected queued events: %+v", queued)
	}
}

func TestSessionInputRequestMapperBindings(t *testing.T) {
	session := Session{OrganizationUUID: "org", WorkspaceUUID: "workspace", UUID: "session"}
	request := SessionInputRequest{Key: "request", Fingerprint: "fingerprint"}
	find := buildSessionInputRequestMapperFind(yourbatis.DialectPostgres, session, request)
	assertMapperSQLContains(t, find, "WHERE organization_uuid = $1 AND workspace_uuid = $2 AND session_uuid = $3 AND request_key = $4")
	assertMapperArgumentNames(t, find, []string{"session.OrganizationUUID", "session.WorkspaceUUID", "session.UUID", "request.Key"})

	row := sessionInputRequestRow{EventIDs: `["event"]`, SettledInputEventIDs: `[]`, HandoffCompleted: false}
	insert := buildSessionInputRequestMapperInsert(yourbatis.DialectPostgres, session, request, row)
	assertMapperSQLContains(t, insert, "VALUES ($1, $2, $3, $4, $5, CAST($6 AS jsonb), CAST($7 AS jsonb), $8)")
	assertMapperArgumentNames(t, insert, []string{"session.OrganizationUUID", "session.WorkspaceUUID", "session.UUID", "request.Key", "request.Fingerprint", "row.EventIDs", "row.SettledInputEventIDs", "row.HandoffCompleted"})
	values := make([]any, 0, len(insert.Args))
	for _, arg := range insert.Args {
		values = append(values, arg.Value)
	}
	if !slices.Equal(values, []any{"org", "workspace", "session", "request", "fingerprint", `["event"]`, `[]`, false}) {
		t.Fatalf("insert args = %v", values)
	}

	completed := buildSessionInputRequestMapperCompleteHandoff(yourbatis.DialectPostgres, session, request)
	assertMapperSQLContains(t, completed, "SET handoff_completed = true, claimed_until = NULL WHERE organization_uuid = $1 AND workspace_uuid = $2 AND session_uuid = $3 AND request_key = $4 AND fingerprint = $5")
	assertMapperArgumentNames(t, completed, []string{"session.OrganizationUUID", "session.WorkspaceUUID", "session.UUID", "request.Key", "request.Fingerprint"})

	now := time.Date(2026, time.August, 5, 12, 0, 0, 0, time.UTC)
	graceCutoff := now.Add(-time.Second)
	claimUntil := now.Add(15 * time.Second)
	for _, contract := range []mapperBuilderContract{
		{
			statement:         sessionInputRequestMapperCompleteHandoffByIDStatement,
			bound:             buildSessionInputRequestMapperCompleteHandoffByID(yourbatis.DialectPostgres, 42),
			wantID:            "SessionInputRequestMapper.CompleteHandoffByID",
			wantKind:          yourbatis.StatementUpdate,
			wantArgumentNames: []string{"id"},
			wantSQLFragments:  []string{"SET handoff_completed = true, claimed_until = NULL", "WHERE id = $1"},
		},
		{
			statement:         sessionInputRequestMapperCompletePendingBySessionStatement,
			bound:             buildSessionInputRequestMapperCompletePendingBySession(yourbatis.DialectPostgres, "org", "workspace", "session"),
			wantID:            "SessionInputRequestMapper.CompletePendingBySession",
			wantKind:          yourbatis.StatementUpdate,
			wantArgumentNames: []string{"organizationUUID", "workspaceUUID", "sessionUUID"},
			wantSQLFragments:  []string{"SET handoff_completed = true, claimed_until = NULL", "organization_uuid = $1", "workspace_uuid = $2", "session_uuid = $3", "NOT handoff_completed"},
		},
		{
			statement:         sessionInputRequestMapperCompletePendingCoveredByEventsStatement,
			bound:             buildSessionInputRequestMapperCompletePendingCoveredByEvents(yourbatis.DialectPostgres, "org", "workspace", "session", `["sevt_1"]`),
			wantID:            "SessionInputRequestMapper.CompletePendingCoveredByEvents",
			wantKind:          yourbatis.StatementUpdate,
			wantArgumentNames: []string{"organizationUUID", "workspaceUUID", "sessionUUID", "eventIDsJSON"},
			wantSQLFragments:  []string{"SET handoff_completed = true, claimed_until = NULL", "event_ids <@ CAST($4 AS jsonb)"},
		},
		{
			statement:         sessionInputRequestMapperSettleInterruptedPendingBySessionStatement,
			bound:             buildSessionInputRequestMapperSettleInterruptedPendingBySession(yourbatis.DialectPostgres, "org", "workspace", "session"),
			wantID:            "SessionInputRequestMapper.SettleInterruptedPendingBySession",
			wantKind:          yourbatis.StatementUpdate,
			wantArgumentNames: []string{"organizationUUID", "workspaceUUID", "sessionUUID"},
			wantSQLFragments:  []string{"SET handoff_completed = true, claimed_until = NULL", "later_int.event_type = 'user.interrupt'", "retries_exhausted", "e.claim_exhausted"},
		},
		{
			statement:         sessionInputRequestMapperClaimPendingHandoffsStatement,
			bound:             buildSessionInputRequestMapperClaimPendingHandoffs(yourbatis.DialectPostgres, now, graceCutoff, claimUntil, 64),
			wantID:            "SessionInputRequestMapper.ClaimPendingHandoffs",
			wantKind:          yourbatis.StatementUpdate,
			wantArgumentNames: []string{"now", "graceCutoff", "now", "limit", "claimUntil"},
			wantSQLFragments:  []string{"NOT r.handoff_completed", "r.next_attempt_at <= $1", "r.created_at <= $2", "r.claimed_until <= $3", "earlier.id < r.id", "s.status <> 'terminated'", "cs.status = 'active'", "FOR UPDATE OF r SKIP LOCKED", "SET claimed_until = $5", "LIMIT $4"},
		},
		{
			statement:         sessionInputRequestMapperRecordHandoffFailureStatement,
			bound:             buildSessionInputRequestMapperRecordHandoffFailure(yourbatis.DialectPostgres, 42, now),
			wantID:            "SessionInputRequestMapper.RecordHandoffFailure",
			wantKind:          yourbatis.StatementUpdate,
			wantArgumentNames: []string{"nextAttemptAt", "id"},
			wantSQLFragments:  []string{"attempt_count = attempt_count + 1", "next_attempt_at = $1", "claimed_until = NULL", "WHERE id = $2", "NOT handoff_completed"},
		},
	} {
		assertMapperBuilderContract(t, contract)
	}
}
