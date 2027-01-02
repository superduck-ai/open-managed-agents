package db

import (
	"testing"
	"time"

	"github.com/superduck-ai/yourbatis"
)

func TestCodeSessionClaimMapperBuilderContracts(t *testing.T) {
	expiresAt := time.Date(2026, time.October, 18, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name     string
		contract mapperBuilderContract
	}{
		{"lock next claimable", mapperBuilderContract{
			statement: codeSessionClaimMapperLockNextClaimableStatement,
			bound:     buildCodeSessionClaimMapperLockNextClaimable(yourbatis.DialectPostgres, 10),
			wantID:    "CodeSessionClaimMapper.LockNextClaimable", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"leaseGraceSeconds"},
			wantSQLFragments: []string{
				"worker_transport}' = 'claim'",
				"cs.worker_claim_requested_at IS NOT NULL",
				"cs.worker_lease_expires_at < NOW() - make_interval(secs => $1)",
				"s.organization_uuid = cs.organization_uuid",
				"ORDER BY cs.worker_claim_requested_at ASC, cs.uuid ASC",
				"LIMIT 1",
				"FOR UPDATE OF cs SKIP LOCKED",
			},
		}},
		{"requeue recoverable", mapperBuilderContract{
			statement: codeSessionClaimMapperRequeueRecoverableStatement,
			bound:     buildCodeSessionClaimMapperRequeueRecoverable(yourbatis.DialectPostgres, 10, 100),
			wantID:    "CodeSessionClaimMapper.RequeueRecoverable", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{"leaseGraceSeconds", "limit", "leaseGraceSeconds", "limit", "leaseGraceSeconds", "limit"},
			wantSQLFragments: []string{
				"worker_transport}' = 'claim'",
				"cs.worker_claim_requested_at IS NULL",
				"cs.worker_lease_expires_at < NOW() - make_interval(secs => $1)",
				"s.status IN ('running', 'rescheduling')",
				"UNION ALL",
				"s.status = 'idle' AND s.archived_at IS NULL",
				"FROM jsonb_each(",
				"entry.k = 'managed_agent_tool_permission_request'",
				"(cs.worker_external_metadata -> ('managed_agent_tool_permission_request:' || (entry.v->>'public_event_id'))) IS NULL",
				"ans.event_type IN ('user.custom_tool_result', 'user.tool_confirmation', 'user.tool_result')",
				"ans.tool_use_id IS NOT NULL",
				"sha256(",
				"intr.event_type = 'user.interrupt'",
				"COALESCE(NULLIF(req.v->>'session_thread_id', ''), primary_thread.external_id)",
				"cs.worker_status = 'requires_action'",
				"e.workspace_uuid = cs.workspace_uuid AND e.session_uuid = cs.session_uuid",
				"e.payload->>'session_thread_id' =",
				"ORDER BY e.id DESC LIMIT 1",
				"FOR UPDATE OF cs SKIP LOCKED",
				"SET worker_claim_requested_at = NOW(), worker_claim_is_recovery = TRUE, worker_claim_trace_parent = NULL",
				"RETURNING cs.external_id",
			},
		}},
		{"claim", mapperBuilderContract{
			statement: codeSessionClaimMapperClaimStatement,
			bound: buildCodeSessionClaimMapperClaim(yourbatis.DialectPostgres, claimCodeSessionParams{
				UUID: "code-session-uuid", WorkerID: "worker", ClaimExpiresAt: expiresAt, OAuthAccessTokenHash: "hash",
			}),
			wantID: "CodeSessionClaimMapper.Claim", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames:          []string{"params.OAuthAccessTokenHash", "params.WorkerID", "params.ClaimExpiresAt", "params.UUID"},
			wantSensitiveArgumentNames: []string{"params.OAuthAccessTokenHash"},
			wantSQLFragments:           []string{"current_worker_epoch = current_worker_epoch + 1", "worker_lease_expires_at = NULL", "worker_registered_at = NULL", "RETURNING current_worker_epoch"},
		}},
		{"release after failure", mapperBuilderContract{
			statement: codeSessionClaimMapperReleaseStatement,
			bound: buildCodeSessionClaimMapperRelease(yourbatis.DialectPostgres, releaseCodeSessionClaimParams{
				ExternalID: "cse_test", WorkerID: "worker", Epoch: 2, Kind: CodeSessionClaimReleaseRetry,
			}),
			wantID: "CodeSessionClaimMapper.Release", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{"params.ExternalID", "params.Epoch", "params.WorkerID"},
			wantSQLFragments:  []string{"worker_claim_requested_at = COALESCE(worker_claim_requested_at, NOW())", "LEAST(5 * POWER(2, GREATEST(worker_claim_attempts - 1, 0)), 300)", "worker_claimed_by = $3"},
		}},
		{"release on shutdown", mapperBuilderContract{
			statement: codeSessionClaimMapperReleaseStatement,
			bound: buildCodeSessionClaimMapperRelease(yourbatis.DialectPostgres, releaseCodeSessionClaimParams{
				ExternalID: "cse_test", WorkerID: "worker", Epoch: 2, Kind: CodeSessionClaimReleaseHandoff,
			}),
			wantID: "CodeSessionClaimMapper.Release", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{"params.ExternalID", "params.Epoch", "params.WorkerID"},
			wantSQLFragments:  []string{"worker_claim_requested_at = COALESCE(worker_claim_requested_at, NOW())", "worker_claim_expires_at = NOW()", "worker_claim_attempts = GREATEST(worker_claim_attempts - 1, 0)"},
		}},
		{"release when idle", mapperBuilderContract{
			statement: codeSessionClaimMapperReleaseStatement,
			bound: buildCodeSessionClaimMapperRelease(yourbatis.DialectPostgres, releaseCodeSessionClaimParams{
				ExternalID: "cse_test", WorkerID: "worker", Epoch: 2, Kind: CodeSessionClaimReleaseIdle,
			}),
			wantID: "CodeSessionClaimMapper.Release", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{"params.ExternalID", "params.Epoch", "params.WorkerID"},
			wantSQLFragments: []string{
				"worker_lease_expires_at = NULL", "worker_claim_expires_at = CASE",
				"worker_claim_requested_at IS NULL AND NOT worker_turn_started",
				"s.organization_uuid = cs.organization_uuid", "s.workspace_uuid = cs.workspace_uuid",
				"s.status IN ('running', 'rescheduling')", "cs.worker_status = 'requires_action'",
				"LEAST(5 * POWER(2, GREATEST(worker_claim_attempts - 1, 0)), 300)",
				"WHEN worker_claim_requested_at IS NOT NULL AND worker_registered_at IS NOT NULL THEN 0",
			},
		}},
		{"heartbeat lease lock reads transport", mapperBuilderContract{
			statement: codeSessionMapperLockWorkerLeaseByExternalIDStatement,
			bound:     buildCodeSessionMapperLockWorkerLeaseByExternalID(yourbatis.DialectPostgres, "cse_test"),
			wantID:    "CodeSessionMapper.LockWorkerLeaseByExternalID", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"codeSessionExternalID"},
			wantSQLFragments:  []string{"metadata #>> '{config,worker_transport}'", "AS worker_transport", "FOR UPDATE"},
		}},
		{"lock exhausted", mapperBuilderContract{
			statement: codeSessionClaimMapperLockExhaustedStatement,
			bound:     buildCodeSessionClaimMapperLockExhausted(yourbatis.DialectPostgres, "workspace", "session", "code", 4),
			wantID:    "CodeSessionClaimMapper.LockExhausted", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"workspaceUUID", "sessionUUID", "codeSessionUUID", "epoch"},
			wantSQLFragments: []string{
				"workspace_uuid = $1 AND session_uuid = $2", "uuid = $3 AND current_worker_epoch = $4",
				"status = 'active' AND deleted_at IS NULL", "worker_claimed_by IS NULL AND worker_claim_attempts > 0",
				"worker_claim_expires_at IS NOT NULL FOR UPDATE",
			},
		}},
		{"reset exhausted", mapperBuilderContract{
			statement: codeSessionClaimMapperResetExhaustedStatement,
			bound:     buildCodeSessionClaimMapperResetExhausted(yourbatis.DialectPostgres, "code-session-uuid", 4),
			wantID:    "CodeSessionClaimMapper.ResetExhausted", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{"uuid", "epoch"},
			wantSQLFragments:  []string{"worker_claim_attempts = 0", "current_worker_epoch = $2", "worker_claimed_by IS NULL"},
		}},
		{"hold exhausted", mapperBuilderContract{
			statement: codeSessionClaimMapperHoldExhaustedStatement,
			bound:     buildCodeSessionClaimMapperHoldExhausted(yourbatis.DialectPostgres, "code-session-uuid", expiresAt),
			wantID:    "CodeSessionClaimMapper.HoldExhausted", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{"holdUntil", "uuid"},
			wantSQLFragments:  []string{"current_worker_epoch = current_worker_epoch + CASE WHEN worker_claimed_by IS NULL THEN 0 ELSE 1 END", "worker_claimed_by = NULL", "CASE WHEN worker_claimed_by IS NULL THEN worker_claim_requested_at END", "RETURNING current_worker_epoch"},
		}},
		{"fail permanently", mapperBuilderContract{
			statement: codeSessionClaimMapperFailPermanentlyStatement,
			bound: buildCodeSessionClaimMapperFailPermanently(yourbatis.DialectPostgres, failCodeSessionClaimParams{
				ExternalID: "cse_test", WorkerID: "worker", Epoch: 2, MaxAttempts: 5, HoldUntil: expiresAt,
			}),
			wantID: "CodeSessionClaimMapper.FailPermanently", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{"params.HoldUntil", "params.MaxAttempts", "params.ExternalID", "params.Epoch", "params.WorkerID"},
			wantSQLFragments:  []string{"current_worker_epoch = current_worker_epoch + 1", "worker_claimed_by = NULL", "GREATEST(worker_claim_attempts, $2)", "worker_claimed_by = $5", "RETURNING uuid, current_worker_epoch, workspace_uuid, session_external_id"},
		}},
		{"request", mapperBuilderContract{
			statement: codeSessionClaimMapperRequestStatement,
			bound:     buildCodeSessionClaimMapperRequest(yourbatis.DialectPostgres, "org-uuid", "workspace-uuid", "cse_test", new("00-0123456789abcdef0123456789abcdef-0123456789abcdef-01")),
			wantID:    "CodeSessionClaimMapper.Request", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{"traceParent", "organizationUUID", "workspaceUUID", "externalID"},
			wantSQLFragments: []string{
				"worker_claim_trace_parent = CASE WHEN worker_claim_requested_at IS NULL OR worker_claim_trace_parent IS NULL THEN $1 ELSE worker_claim_trace_parent END",
				"COALESCE(worker_claim_requested_at, NOW())", "status = 'active'",
				"worker_claim_requested_at IS NULL AND worker_claimed_by IS NOT NULL AND worker_lease_expires_at IS NULL",
				"worker_registered_at IS NOT NULL AND NOT worker_turn_started",
				"THEN NULL ELSE worker_claim_expires_at END", "THEN 0 ELSE worker_claim_attempts END",
			},
		}},
		{"request if claim transport", mapperBuilderContract{
			statement: codeSessionClaimMapperRequestIfClaimTransportStatement,
			bound:     buildCodeSessionClaimMapperRequestIfClaimTransport(yourbatis.DialectPostgres, "org-uuid", "workspace-uuid", "cse_test"),
			wantID:    "CodeSessionClaimMapper.RequestIfClaimTransport", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{"organizationUUID", "workspaceUUID", "externalID"},
			wantSQLFragments: []string{
				"worker_claim_trace_parent = CASE WHEN worker_claim_requested_at IS NULL THEN NULL ELSE worker_claim_trace_parent END",
				"worker_claim_requested_at = COALESCE(worker_claim_requested_at, NOW())",
				"worker_claim_requested_at IS NULL AND worker_claimed_by IS NOT NULL AND worker_lease_expires_at IS NULL",
				"worker_registered_at IS NOT NULL AND NOT worker_turn_started",
				"metadata #>> '{config,worker_transport}' = 'claim'",
			},
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) { assertMapperBuilderContract(t, test.contract) })
	}
}
