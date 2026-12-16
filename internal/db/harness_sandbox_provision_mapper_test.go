package db

import (
	"testing"
	"time"

	"github.com/superduck-ai/yourbatis"
)

func TestHarnessSandboxProvisionMapperBindings(t *testing.T) {
	now := time.Date(2026, time.December, 10, 12, 0, 0, 0, time.UTC)
	ref := HarnessTurnRef{UUID: "turn-1", OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", SessionUUID: "sess-1", ThreadUUID: "thread-1"}

	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         harnessSandboxProvisionMapperLockSessionByUUIDStatement,
		bound:             buildHarnessSandboxProvisionMapperLockSessionByUUID(yourbatis.DialectPostgres, "sess-1"),
		wantID:            "HarnessSandboxProvisionMapper.LockSessionByUUID",
		wantKind:          yourbatis.StatementSelect,
		wantArgumentNames: []string{"sessionUUID"},
		wantSQLFragments:  []string{"FROM sessions", "uuid = $1", "FOR UPDATE"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         harnessSandboxProvisionMapperLockCodeSessionByUUIDStatement,
		bound:             buildHarnessSandboxProvisionMapperLockCodeSessionByUUID(yourbatis.DialectPostgres, "cs-1"),
		wantID:            "HarnessSandboxProvisionMapper.LockCodeSessionByUUID",
		wantKind:          yourbatis.StatementSelect,
		wantArgumentNames: []string{"codeSessionUUID"},
		wantSQLFragments:  []string{"FROM code_sessions", "uuid = $1", "FOR UPDATE"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         harnessSandboxProvisionMapperInsertStatement,
		bound:             buildHarnessSandboxProvisionMapperInsert(yourbatis.DialectPostgres, harnessSandboxProvisionInsertParams{UUID: "prov-1", OrganizationUUID: "org-1", WorkspaceUUID: "ws-1", SessionUUID: "sess-1", CodeSessionUUID: "cs-1", Generation: 1, MaxAttempts: 3, DeadlineAt: now, NextRetryAt: now}),
		wantID:            "HarnessSandboxProvisionMapper.Insert",
		wantKind:          yourbatis.StatementInsert,
		wantArgumentNames: []string{"params.UUID", "params.OrganizationUUID", "params.WorkspaceUUID", "params.SessionUUID", "params.CodeSessionUUID", "params.Generation", "params.MaxAttempts", "params.DeadlineAt", "params.NextRetryAt"},
		wantSQLFragments:  []string{"INSERT INTO harness_sandbox_provisions", "'queued'", "RETURNING"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         harnessSandboxProvisionMapperParkToolWaitingSandboxStatement,
		bound:             buildHarnessSandboxProvisionMapperParkToolWaitingSandbox(yourbatis.DialectPostgres, ref, "tool-1", 0, 2),
		wantID:            "HarnessSandboxProvisionMapper.ParkToolWaitingSandbox",
		wantKind:          yourbatis.StatementUpdate,
		wantArgumentNames: []string{"generation", "ref.SessionUUID", "ref.ThreadUUID", "ref.UUID", "toolUUID", "dispatchAttempt"},
		wantSQLFragments:  []string{"SET dispatch_state = 'waiting_sandbox'", "sandbox_provision_generation = $1", "dispatch_state = 'queued'", "dispatch_attempt = $6"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         harnessSandboxProvisionMapperMarkPublishedStatement,
		bound:             buildHarnessSandboxProvisionMapperMarkPublished(yourbatis.DialectPostgres, "cs-1", 2, 1),
		wantID:            "HarnessSandboxProvisionMapper.MarkPublished",
		wantKind:          yourbatis.StatementUpdate,
		wantArgumentNames: []string{"codeSessionUUID", "generation", "attempt"},
		wantSQLFragments:  []string{"SET published_at = NOW()", "code_session_uuid = $1", "generation = $2", "attempt = $3", "state = 'queued'", "published_at IS NULL"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         harnessSandboxProvisionMapperMarkRunningStatement,
		bound:             buildHarnessSandboxProvisionMapperMarkRunning(yourbatis.DialectPostgres, harnessSandboxProvisionRunningParams{CodeSessionUUID: "cs-1", Generation: 2, Attempt: 1, WorkerUUID: "w-1", LeaseExpiresAt: now}),
		wantID:            "HarnessSandboxProvisionMapper.MarkRunning",
		wantKind:          yourbatis.StatementUpdate,
		wantArgumentNames: []string{"params.WorkerUUID", "params.LeaseExpiresAt", "params.CodeSessionUUID", "params.Generation", "params.Attempt"},
		wantSQLFragments:  []string{"SET state = 'running'", "state = 'queued'"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         harnessSandboxProvisionMapperRenewLeaseStatement,
		bound:             buildHarnessSandboxProvisionMapperRenewLease(yourbatis.DialectPostgres, "prov-1", 2, 1, "w-1", now),
		wantID:            "HarnessSandboxProvisionMapper.RenewLease",
		wantKind:          yourbatis.StatementUpdate,
		wantArgumentNames: []string{"leaseExpiresAt", "provisionUUID", "generation", "attempt", "workerUUID"},
		wantSQLFragments:  []string{"SET lease_expires_at = $1", "p.deadline_at > NOW()", "p.lease_expires_at > clock_timestamp()", "EXISTS ("},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         harnessSandboxProvisionMapperReleaseWaitingToolsForGenerationStatement,
		bound:             buildHarnessSandboxProvisionMapperReleaseWaitingToolsForGeneration(yourbatis.DialectPostgres, "sess-1", 2),
		wantID:            "HarnessSandboxProvisionMapper.ReleaseWaitingToolsForGeneration",
		wantKind:          yourbatis.StatementUpdate,
		wantArgumentNames: []string{"sessionUUID", "generation"},
		wantSQLFragments:  []string{"SET dispatch_state = 'queued'", "dispatch_attempt = dispatch_attempt + 1", "sandbox_provision_generation = $2"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:                  harnessSandboxProvisionMapperScheduleRetryStatement,
		bound:                      buildHarnessSandboxProvisionMapperScheduleRetry(yourbatis.DialectPostgres, harnessSandboxProvisionRetryParams{UUID: "prov-1", Generation: 2, Attempt: 0, WorkerUUID: "w-1", NextRetryAt: now, LastError: "transient"}),
		wantID:                     "HarnessSandboxProvisionMapper.ScheduleRetry",
		wantKind:                   yourbatis.StatementUpdate,
		wantArgumentNames:          []string{"params.NextRetryAt", "params.LastError", "params.UUID", "params.Generation", "params.Attempt", "params.WorkerUUID"},
		wantSensitiveArgumentNames: []string{"params.LastError"},
		wantSQLFragments:           []string{"SET state = 'queued'", "attempt = attempt + 1", "published_at = NULL"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:                  harnessSandboxProvisionMapperMarkFailedStatement,
		bound:                      buildHarnessSandboxProvisionMapperMarkFailed(yourbatis.DialectPostgres, harnessSandboxProvisionFailParams{UUID: "prov-1", Generation: 2, Attempt: 2, WorkerUUID: "w-1", LastError: "bad package"}),
		wantID:                     "HarnessSandboxProvisionMapper.MarkFailed",
		wantKind:                   yourbatis.StatementUpdate,
		wantArgumentNames:          []string{"params.LastError", "params.UUID", "params.Generation", "params.Attempt", "params.WorkerUUID"},
		wantSensitiveArgumentNames: []string{"params.LastError"},
		wantSQLFragments:           []string{"SET state = 'failed'", "state = 'running'"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         harnessSandboxProvisionMapperCancelQueuedWithoutWaitingToolsStatement,
		bound:             buildHarnessSandboxProvisionMapperCancelQueuedWithoutWaitingTools(yourbatis.DialectPostgres, "sess-1"),
		wantID:            "HarnessSandboxProvisionMapper.CancelQueuedWithoutWaitingTools",
		wantKind:          yourbatis.StatementUpdate,
		wantArgumentNames: []string{"sessionUUID"},
		wantSQLFragments:  []string{"SET state = 'cancelled'", "p.state = 'queued'", "NOT EXISTS"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         harnessSandboxProvisionMapperDeleteBySessionStatement,
		bound:             buildHarnessSandboxProvisionMapperDeleteBySession(yourbatis.DialectPostgres, "sess-1"),
		wantID:            "HarnessSandboxProvisionMapper.DeleteBySession",
		wantKind:          yourbatis.StatementDelete,
		wantArgumentNames: []string{"sessionUUID"},
		wantSQLFragments:  []string{"DELETE FROM harness_sandbox_provisions", "session_uuid = $1"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:                  environmentSandboxMapperRetireCreatingByUUIDStatement,
		bound:                      buildEnvironmentSandboxMapperRetireCreatingByUUID(yourbatis.DialectPostgres, "ws-1", "sbx-1", "stale", now),
		wantID:                     "EnvironmentSandboxMapper.RetireCreatingByUUID",
		wantKind:                   yourbatis.StatementUpdate,
		wantArgumentNames:          []string{"lastError", "stoppedAt", "workspaceUUID", "sandboxUUID"},
		wantSensitiveArgumentNames: []string{"lastError"},
		wantSQLFragments:           []string{"SET state = 'failed'", "state = 'creating'"},
	})
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement:         environmentSandboxMapperMarkRunningIfCreatingStatement,
		bound:             buildEnvironmentSandboxMapperMarkRunningIfCreating(yourbatis.DialectPostgres, "ws-1", "sbx-1", "e2b-1"),
		wantID:            "EnvironmentSandboxMapper.MarkRunningIfCreating",
		wantKind:          yourbatis.StatementUpdate,
		wantArgumentNames: []string{"workspaceUUID", "sandboxUUID", "providerSandboxID"},
		wantSQLFragments:  []string{"SET state = 'running'", "state = 'creating'", "provider_sandbox_id = $3"},
	})
}
