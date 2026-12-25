package db

import (
	"context"
	"testing"
	"time"

	"github.com/superduck-ai/yourbatis"
)

func TestEnvironmentPrebuildTemplateMapperWriteContracts(t *testing.T) {
	now := time.Date(2026, time.December, 25, 0, 0, 0, 0, time.UTC)
	job := int64(42)
	params := environmentPrebuildTemplateWriteParams{
		OrganizationUUID: "org", WorkspaceUUID: "workspace", EnvironmentUUID: "env", BuildJobID: &job,
		APIURL: "https://cube.example", TemplateID: "tpl-a", RemoteJobID: "job-a", Reason: "superseded", Now: now,
	}
	insertArguments := []string{"params.OrganizationUUID", "params.WorkspaceUUID", "params.EnvironmentUUID", "params.BuildJobID", "params.APIURL", "params.TemplateID", "params.RemoteJobID"}
	for _, tc := range []struct {
		name     string
		contract mapperBuilderContract
	}{
		{"upsert building", mapperBuilderContract{
			statement: environmentPrebuildTemplateMapperUpsertBuildingStatement,
			bound:     buildEnvironmentPrebuildTemplateMapperUpsertBuilding(yourbatis.DialectPostgres, params),
			wantID:    "EnvironmentPrebuildTemplateMapper.UpsertBuilding", wantKind: yourbatis.StatementInsert,
			wantArgumentNames: append(append([]string{}, insertArguments...), "params.Now", "params.Now"),
			wantSQLFragments:  []string{"'building'", "ON CONFLICT (template_id) DO UPDATE", "WHERE environment_prebuild_templates.state = 'building'", "environment_prebuild_templates.remote_job_id <> EXCLUDED.remote_job_id"},
		}},
		{"upsert active", mapperBuilderContract{
			statement: environmentPrebuildTemplateMapperUpsertActiveStatement,
			bound:     buildEnvironmentPrebuildTemplateMapperUpsertActive(yourbatis.DialectPostgres, params),
			wantID:    "EnvironmentPrebuildTemplateMapper.UpsertActive", wantKind: yourbatis.StatementInsert,
			wantArgumentNames: append(append([]string{}, insertArguments...), "params.Now", "params.Now"),
			wantSQLFragments: []string{"'active'", "api_url = COALESCE(NULLIF(environment_prebuild_templates.api_url, ''), EXCLUDED.api_url)",
				"unreferenced_at = NULL", "WHERE environment_prebuild_templates.state IN ('building', 'active')"},
		}},
		{"upsert pending delete", mapperBuilderContract{
			statement: environmentPrebuildTemplateMapperUpsertPendingDeleteStatement,
			bound:     buildEnvironmentPrebuildTemplateMapperUpsertPendingDelete(yourbatis.DialectPostgres, params),
			wantID:    "EnvironmentPrebuildTemplateMapper.UpsertPendingDelete", wantKind: yourbatis.StatementInsert,
			wantArgumentNames: append(append([]string{}, insertArguments...), "params.Reason", "params.Now", "params.Now", "params.Now"),
			wantSQLFragments: []string{"'pending_delete'", "unreferenced_at = COALESCE(environment_prebuild_templates.unreferenced_at, EXCLUDED.unreferenced_at)",
				"WHERE environment_prebuild_templates.state IN ('building', 'active')"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) { assertMapperBuilderContract(t, tc.contract) })
	}
}

func TestEnvironmentPrebuildTemplateMapperMarkPendingScopes(t *testing.T) {
	now := time.Now()
	job := int64(7)
	t.Run("job scoped building rows", func(t *testing.T) {
		assertMapperBuilderContract(t, mapperBuilderContract{
			statement: environmentPrebuildTemplateMapperMarkPendingDeleteForEnvironmentStatement,
			bound: buildEnvironmentPrebuildTemplateMapperMarkPendingDeleteForEnvironment(yourbatis.DialectPostgres, environmentPrebuildTemplateMarkParams{
				WorkspaceUUID: "workspace", EnvironmentUUID: "env", BuildJobID: &job, Reason: "build_superseded", Now: now,
			}),
			wantID: "EnvironmentPrebuildTemplateMapper.MarkPendingDeleteForEnvironment", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{"params.Reason", "params.Now", "params.Now", "params.WorkspaceUUID", "params.EnvironmentUUID", "params.BuildJobID"},
			wantSQLFragments:  []string{"c.workspace_uuid = $4", "c.environment_uuid = $5", "c.state = 'building' AND c.build_job_id = $6", "ORDER BY c.uuid", "FOR UPDATE"},
			wantSQLAbsent:     []string{"c.template_id <>"},
		})
	})
	t.Run("environment rows except kept template", func(t *testing.T) {
		assertMapperBuilderContract(t, mapperBuilderContract{
			statement: environmentPrebuildTemplateMapperMarkPendingDeleteForEnvironmentStatement,
			bound: buildEnvironmentPrebuildTemplateMapperMarkPendingDeleteForEnvironment(yourbatis.DialectPostgres, environmentPrebuildTemplateMarkParams{
				WorkspaceUUID: "workspace", EnvironmentUUID: "env", ExcludeTemplateID: "tpl-keep", Reason: "superseded", Now: now,
			}),
			wantID: "EnvironmentPrebuildTemplateMapper.MarkPendingDeleteForEnvironment", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{"params.Reason", "params.Now", "params.Now", "params.WorkspaceUUID", "params.EnvironmentUUID", "params.ExcludeTemplateID"},
			wantSQLFragments:  []string{"c.state IN ('building', 'active') AND c.template_id <> $6"},
			wantSQLAbsent:     []string{"c.build_job_id ="},
		})
	})
}

func TestEnvironmentPrebuildTemplateMapperSweepContracts(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name     string
		contract mapperBuilderContract
	}{
		{"adopt untracked", mapperBuilderContract{
			statement: environmentPrebuildTemplateMapperAdoptUntrackedStatement,
			bound:     buildEnvironmentPrebuildTemplateMapperAdoptUntracked(yourbatis.DialectPostgres, now),
			wantID:    "EnvironmentPrebuildTemplateMapper.AdoptUntracked", wantKind: yourbatis.StatementInsert,
			wantArgumentNames: []string{"now", "now"},
			wantSQLFragments: []string{"SELECT DISTINCT ON (e.resolved_template)", "e.resolved_build_job_id IS NOT NULL",
				"e.resolved_template <> 'managed-agent-sandbox'", "ON CONFLICT (template_id) DO NOTHING"},
		}},
		{"orphaned active", mapperBuilderContract{
			statement: environmentPrebuildTemplateMapperReconcileOrphanedActiveStatement,
			bound:     buildEnvironmentPrebuildTemplateMapperReconcileOrphanedActive(yourbatis.DialectPostgres, 20, now),
			wantID:    "EnvironmentPrebuildTemplateMapper.ReconcileOrphanedActive", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{"now", "now", "limit"},
			wantSQLFragments: []string{"'unbound_orphaned'", "e.resolved_template = c.template_id AND e.resolved_template <> ''",
				"e.archived_at IS NULL", "LIMIT $3", "FOR UPDATE SKIP LOCKED"},
		}},
		{"orphaned building", mapperBuilderContract{
			statement: environmentPrebuildTemplateMapperReconcileOrphanedBuildingStatement,
			bound:     buildEnvironmentPrebuildTemplateMapperReconcileOrphanedBuilding(yourbatis.DialectPostgres, 20, now),
			wantID:    "EnvironmentPrebuildTemplateMapper.ReconcileOrphanedBuilding", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{"now", "now", "limit"},
			wantSQLFragments: []string{"'build_orphaned'", "e.workspace_uuid = c.workspace_uuid", "e.build_job_id = c.build_job_id",
				"FOR UPDATE SKIP LOCKED"},
		}},
		{"stale building", mapperBuilderContract{
			statement: environmentPrebuildTemplateMapperListStaleBuildingStatement,
			bound:     buildEnvironmentPrebuildTemplateMapperListStaleBuilding(yourbatis.DialectPostgres, now, 20),
			wantID:    "EnvironmentPrebuildTemplateMapper.ListStaleBuilding", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"createdBefore", "limit"},
			wantSQLFragments:  []string{"t.created_at <= $1", "e.resolved_template IS DISTINCT FROM t.template_id", "LIMIT $2"},
		}},
		{"mark building orphaned", mapperBuilderContract{
			statement: environmentPrebuildTemplateMapperMarkBuildingOrphanedStatement,
			bound:     buildEnvironmentPrebuildTemplateMapperMarkBuildingOrphaned(yourbatis.DialectPostgres, "workspace", "row", now),
			wantID:    "EnvironmentPrebuildTemplateMapper.MarkBuildingOrphaned", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{"now", "now", "workspaceUUID", "templateUUID"},
			wantSQLFragments:  []string{"workspace_uuid = $3", "uuid = $4", "state = 'building'"},
		}},
		{"backlog", mapperBuilderContract{
			statement: environmentPrebuildTemplateMapperCountBacklogStatement,
			bound:     buildEnvironmentPrebuildTemplateMapperCountBacklog(yourbatis.DialectPostgres),
			wantID:    "EnvironmentPrebuildTemplateMapper.CountBacklog", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{},
			wantSQLFragments:  []string{"AS untracked_count", "AS orphaned_active_count", "AS orphaned_building_count"},
			wantSQLAbsent:     []string{"aged_count"},
		}},
		{"aged pending scoped to eligible endpoints", mapperBuilderContract{
			statement: environmentPrebuildTemplateMapperCountAgedPendingStatement,
			bound:     buildEnvironmentPrebuildTemplateMapperCountAgedPending(yourbatis.DialectPostgres, []string{"https://cube.example", ""}, now),
			wantID:    "EnvironmentPrebuildTemplateMapper.CountAgedPending", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"agedBefore", "apiURL", "apiURL"},
			wantSQLFragments: []string{"COUNT(*) AS aged_count", "MIN(t.unreferenced_at) AS oldest_aged_at",
				"t.state = 'pending_delete' AND t.unreferenced_at < $1", "t.api_url IN ( $2 , $3 )"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) { assertMapperBuilderContract(t, tc.contract) })
	}
}

func TestEnvironmentPrebuildTemplateMapperListDueBranches(t *testing.T) {
	now := time.Now()
	t.Run("active batch filters eligible endpoints", func(t *testing.T) {
		assertMapperBuilderContract(t, mapperBuilderContract{
			statement: environmentPrebuildTemplateMapperListDueStatement,
			bound: buildEnvironmentPrebuildTemplateMapperListDue(yourbatis.DialectPostgres, environmentPrebuildTemplateDueParams{
				EligibleAPIURLs: []string{"https://cube.example", ""}, Cutoff: now, Now: now, Limit: 20,
			}),
			wantID: "EnvironmentPrebuildTemplateMapper.ListDue", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"params.Cutoff", "params.Now", "params.Now", "apiURL", "apiURL", "params.Limit"},
			wantSQLFragments: []string{"t.state = 'pending_delete' AND t.unreferenced_at <= $1", "t.state = 'deleting' AND t.next_attempt_at <= $3",
				"t.api_url IN ( $4 , $5 )", "ORDER BY COALESCE(t.next_attempt_at, t.unreferenced_at), t.uuid", "LIMIT $6"},
			wantSQLAbsent: []string{"t.uuid >"},
		})
	})
	t.Run("dry run pages by uuid without endpoint filter", func(t *testing.T) {
		assertMapperBuilderContract(t, mapperBuilderContract{
			statement: environmentPrebuildTemplateMapperListDueStatement,
			bound: buildEnvironmentPrebuildTemplateMapperListDue(yourbatis.DialectPostgres, environmentPrebuildTemplateDueParams{
				DryRun: true, Cutoff: now, Now: now, After: "cursor", Limit: 100,
			}),
			wantID: "EnvironmentPrebuildTemplateMapper.ListDue", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"params.Cutoff", "params.Now", "params.Now", "params.After", "params.Limit"},
			wantSQLFragments:  []string{"t.uuid > $4", "ORDER BY t.uuid", "LIMIT $5"},
			wantSQLAbsent:     []string{"t.api_url IN"},
		})
	})
	t.Run("dry run first page", func(t *testing.T) {
		bound := buildEnvironmentPrebuildTemplateMapperListDue(yourbatis.DialectPostgres, environmentPrebuildTemplateDueParams{DryRun: true, Cutoff: now, Now: now, Limit: 100})
		if containsMapperSQL(bound.SQL, "t.uuid >") || len(bound.Args) != 4 {
			t.Fatalf("first dry-run page = %s %+v", bound.SQL, bound.Args)
		}
	})
}

func TestEnvironmentPrebuildTemplateMapperReclamationContracts(t *testing.T) {
	now := time.Now()
	status := 409
	for _, tc := range []struct {
		name     string
		contract mapperBuilderContract
	}{
		{"find", mapperBuilderContract{
			statement: environmentPrebuildTemplateMapperFindByUUIDStatement,
			bound:     buildEnvironmentPrebuildTemplateMapperFindByUUID(yourbatis.DialectPostgres, "workspace", "row"),
			wantID:    "EnvironmentPrebuildTemplateMapper.FindByUUID", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"workspaceUUID", "templateUUID"},
			wantSQLFragments:  []string{"t.workspace_uuid = $1 AND t.uuid = $2"},
			wantSQLAbsent:     []string{"FOR UPDATE"},
		}},
		{"lock", mapperBuilderContract{
			statement: environmentPrebuildTemplateMapperLockByUUIDStatement,
			bound:     buildEnvironmentPrebuildTemplateMapperLockByUUID(yourbatis.DialectPostgres, "workspace", "row"),
			wantID:    "EnvironmentPrebuildTemplateMapper.LockByUUID", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"workspaceUUID", "templateUUID"},
			wantSQLFragments:  []string{"t.workspace_uuid = $1 AND t.uuid = $2", "FOR UPDATE"},
		}},
		{"blocking sandbox", mapperBuilderContract{
			statement: environmentPrebuildTemplateMapperExistsBlockingSandboxStatement,
			bound:     buildEnvironmentPrebuildTemplateMapperExistsBlockingSandbox(yourbatis.DialectPostgres, "tpl-a", now),
			wantID:    "EnvironmentPrebuildTemplateMapper.ExistsBlockingSandbox", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"templateID", "creatingAfter"},
			wantSQLFragments: []string{"s.template = $1", "AND s.state IN ('creating', 'running', 'stopping')",
				"s.state = 'creating' AND s.created_at > $2", "w.uuid = s.work_uuid", "w.deleted_at IS NULL AND w.state <> 'stopped'"},
		}},
		{"restore", mapperBuilderContract{
			statement: environmentPrebuildTemplateMapperRestoreActiveStatement,
			bound:     buildEnvironmentPrebuildTemplateMapperRestoreActive(yourbatis.DialectPostgres, "workspace", "row", now),
			wantID:    "EnvironmentPrebuildTemplateMapper.RestoreActive", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{"now", "workspaceUUID", "templateUUID"},
			wantSQLFragments:  []string{"state = 'active'", "state IN ('pending_delete', 'deleting')"},
		}},
		{"defer", mapperBuilderContract{
			statement: environmentPrebuildTemplateMapperDeferPendingStatement,
			bound:     buildEnvironmentPrebuildTemplateMapperDeferPending(yourbatis.DialectPostgres, "workspace", "row", now, now),
			wantID:    "EnvironmentPrebuildTemplateMapper.DeferPending", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{"nextAttemptAt", "now", "workspaceUUID", "templateUUID"},
			wantSQLFragments:  []string{"state = 'pending_delete', next_attempt_at = $1"},
		}},
		{"mark failed", mapperBuilderContract{
			statement: environmentPrebuildTemplateMapperMarkFailedStatement,
			bound:     buildEnvironmentPrebuildTemplateMapperMarkFailed(yourbatis.DialectPostgres, "workspace", "row", "protected", now),
			wantID:    "EnvironmentPrebuildTemplateMapper.MarkFailed", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{"lastError", "now", "workspaceUUID", "templateUUID"},
			wantSQLFragments:  []string{"state = 'failed'", "state IN ('pending_delete', 'deleting')"},
		}},
		{"claim", mapperBuilderContract{
			statement: environmentPrebuildTemplateMapperClaimDeletingStatement,
			bound: buildEnvironmentPrebuildTemplateMapperClaimDeleting(yourbatis.DialectPostgres, environmentPrebuildTemplateClaimParams{
				WorkspaceUUID: "workspace", TemplateUUID: "row", EligibleAPIURLs: []string{"https://cube.example"}, APIURL: "https://cube.example",
				Cutoff: now, Now: now, LeaseUntil: now,
			}),
			wantID: "EnvironmentPrebuildTemplateMapper.ClaimDeleting", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{"params.LeaseUntil", "params.Now", "params.APIURL", "params.Now", "params.WorkspaceUUID", "params.TemplateUUID", "apiURL", "params.Cutoff", "params.Now", "params.Now"},
			wantSQLFragments: []string{"attempt_count = t.attempt_count + 1", "t.api_url IN ( $7 )",
				"t.state = 'pending_delete' AND t.unreferenced_at <= $8", "t.state = 'deleting' AND t.next_attempt_at <= $10"},
		}},
		{"finish", mapperBuilderContract{
			statement: environmentPrebuildTemplateMapperFinishDeletingStatement,
			bound: buildEnvironmentPrebuildTemplateMapperFinishDeleting(yourbatis.DialectPostgres, environmentPrebuildTemplateOutcomeParams{
				WorkspaceUUID: "workspace", TemplateUUID: "row", AttemptCount: 3, State: PrebuildTemplatePendingDelete,
				NextAttemptAt: &now, HTTPStatus: &status, LastError: "provider returned HTTP 409", Now: now,
			}),
			wantID: "EnvironmentPrebuildTemplateMapper.FinishDeleting", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{"params.State", "params.NextAttemptAt", "params.DeletedAt", "params.HTTPStatus", "params.LastError", "params.Now", "params.WorkspaceUUID", "params.TemplateUUID", "params.AttemptCount"},
			wantSQLFragments:  []string{"deleted_at = COALESCE($3, deleted_at)", "state = 'deleting' AND attempt_count = $9"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) { assertMapperBuilderContract(t, tc.contract) })
	}
}

func TestEnvironmentMapperTemplateReferenceContracts(t *testing.T) {
	for _, tc := range []struct {
		name     string
		contract mapperBuilderContract
	}{
		{"lock including deleted", mapperBuilderContract{
			statement: environmentMapperLockByUUIDIncludingDeletedStatement,
			bound:     buildEnvironmentMapperLockByUUIDIncludingDeleted(yourbatis.DialectPostgres, "workspace", "env"),
			wantID:    "EnvironmentMapper.LockByUUIDIncludingDeleted", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"workspaceUUID", "environmentUUID"},
			wantSQLFragments:  []string{"workspace_uuid = $1 AND uuid = $2", "FOR UPDATE"},
			wantSQLAbsent:     []string{"deleted_at IS NULL"},
		}},
		{"workspace scoped reference lock", mapperBuilderContract{
			statement: environmentMapperLockByUUIDOrResolvedTemplateStatement,
			bound:     buildEnvironmentMapperLockByUUIDOrResolvedTemplate(yourbatis.DialectPostgres, "workspace", "env", "tpl-a"),
			wantID:    "EnvironmentMapper.LockByUUIDOrResolvedTemplate", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"workspaceUUID", "environmentUUID", "templateID"},
			wantSQLFragments:  []string{"WHERE workspace_uuid = $1", "uuid = $2 OR (resolved_template = $3 AND resolved_template <> '')", "ORDER BY uuid", "FOR UPDATE"},
		}},
		{"archived clear keeps updated_at", mapperBuilderContract{
			statement: environmentMapperClearArchivedTemplateRefStatement,
			bound:     buildEnvironmentMapperClearArchivedTemplateRef(yourbatis.DialectPostgres, "workspace", "tpl-a"),
			wantID:    "EnvironmentMapper.ClearArchivedTemplateRef", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{"workspaceUUID", "templateID"},
			wantSQLFragments: []string{"resolved_template = '', resolved_build_job_id = NULL, resolved_packages = NULL, build_job_id = NULL",
				"workspace_uuid = $1", "resolved_template = $2 AND resolved_template <> ''", "archived_at IS NOT NULL AND deleted_at IS NULL"},
			wantSQLAbsent: []string{"updated_at"},
		}},
		{"unscoped active reference check", mapperBuilderContract{
			statement: environmentMapperExistsActiveByResolvedTemplateStatement,
			bound:     buildEnvironmentMapperExistsActiveByResolvedTemplate(yourbatis.DialectPostgres, "tpl-a"),
			wantID:    "EnvironmentMapper.ExistsActiveByResolvedTemplate", wantKind: yourbatis.StatementSelect,
			wantArgumentNames: []string{"templateID"},
			wantSQLFragments:  []string{"resolved_template = $1 AND resolved_template <> ''", "deleted_at IS NULL AND archived_at IS NULL"},
			wantSQLAbsent:     []string{"workspace_uuid"},
		}},
		{"resolve requires active environment", mapperBuilderContract{
			statement: environmentMapperResolvePrebuildStatement,
			bound:     buildEnvironmentMapperResolvePrebuild(yourbatis.DialectPostgres, "workspace", "env", 1, "tpl-a", nil),
			wantID:    "EnvironmentMapper.ResolvePrebuild", wantKind: yourbatis.StatementUpdate,
			wantArgumentNames: []string{"template", "jobID", "packages", "workspaceUUID", "environmentUUID", "jobID"},
			wantSQLFragments:  []string{"deleted_at IS NULL AND archived_at IS NULL"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) { assertMapperBuilderContract(t, tc.contract) })
	}
}

func TestEnvironmentPrebuildTemplateEmptyEligibleEndpointsSkipSQL(t *testing.T) {
	store := &DB{}
	due, err := store.ListDuePrebuildTemplates(context.Background(), PrebuildTemplateDueQuery{Cutoff: time.Now(), Now: time.Now(), Limit: 20})
	if err != nil || due != nil {
		t.Fatalf("empty eligible due = %+v %v", due, err)
	}
	aged, err := store.CountAgedPendingPrebuildTemplates(context.Background(), nil, time.Now())
	if err != nil || aged != (PrebuildTemplateAgedBacklog{}) {
		t.Fatalf("empty eligible aged = %+v %v", aged, err)
	}
	now := time.Now()
	request := TemplateReclamationRequest{Cutoff: now, Now: now}
	if request.due(PrebuildTemplate{State: PrebuildTemplatePendingDelete, UnreferencedAt: &now}) {
		t.Fatal("empty eligible endpoint set must never be due")
	}
}
