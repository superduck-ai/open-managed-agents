//go:build integration

package db

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/superduck-ai/yourbatis"
)

const (
	gcTestOrganization = "91000000-0000-0000-0000-000000000001"
	gcTestWorkspace    = "91000000-0000-0000-0000-000000000002"
	gcOtherWorkspace   = "91000000-0000-0000-0000-000000000003"
	gcActiveEnv        = "91000000-0000-0000-0000-000000000011"
	gcArchivedEnv      = "91000000-0000-0000-0000-000000000012"
	gcDeletedEnv       = "91000000-0000-0000-0000-000000000013"
	gcSharedActiveEnv  = "91000000-0000-0000-0000-000000000014"
	gcSharedArchived   = "91000000-0000-0000-0000-000000000015"
	gcDefaultEnv       = "91000000-0000-0000-0000-000000000016"
	gcCustomBaseEnv    = "91000000-0000-0000-0000-000000000017"
	gcOtherEnv         = "91000000-0000-0000-0000-000000000018"
	gcCurrentAPIURL    = "https://cube.example"
)

type gcTestStore struct {
	ctx      context.Context
	database *sql.DB
	store    *DB
}

func newGCTestStore(t *testing.T) gcTestStore {
	t.Helper()
	address := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if address == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}
	ctx, database, migrations := newIsolatedMigrationTestDatabase(t, address)
	if _, err := migrations.Up(ctx); err != nil {
		t.Fatal(err)
	}
	return gcTestStore{ctx: ctx, database: database, store: &DB{mapperDB: yourbatis.NewDB(database, yourbatis.DialectPostgres)}}
}

func (s gcTestStore) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := s.database.ExecContext(s.ctx, query, args...); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
}

func (s gcTestStore) seedEnvironment(t *testing.T, workspace, uuid, template string, resolvedJob, buildJob any, archived, deleted bool) {
	t.Helper()
	s.exec(t, `
		INSERT INTO environments (uuid, external_id, organization_uuid, workspace_uuid, name, config, metadata, provider,
			resolved_template, resolved_build_job_id, build_job_id, resolved_packages, archived_at, deleted_at, updated_at)
		VALUES ($1, $9, $2, $3, $9,
			'{"type":"cloud"}', '{}', 'e2b', $4, $5, $6, CASE WHEN $5::bigint IS NULL THEN NULL ELSE '{"type":"packages"}'::jsonb END,
			CASE WHEN $7 THEN NOW() - interval '2 hours' END, CASE WHEN $8 THEN NOW() - interval '2 hours' END,
			NOW() - interval '3 hours')`,
		uuid, gcTestOrganization, workspace, template, resolvedJob, buildJob, archived, deleted, gcExternalID(uuid))
}

func gcExternalID(uuid string) string {
	return "env_" + strings.ReplaceAll(uuid, "-", "")[19:]
}

func (s gcTestStore) template(t *testing.T, templateID string) (PrebuildTemplate, string, sql.NullInt64) {
	t.Helper()
	var row PrebuildTemplate
	var lastError string
	var status sql.NullInt64
	err := s.database.QueryRowContext(s.ctx, `
		SELECT uuid, organization_uuid, workspace_uuid, environment_uuid, build_job_id, api_url, template_id, state,
			unreferenced_reason, unreferenced_at, next_attempt_at, attempt_count, created_at, last_error, last_http_status
		FROM environment_prebuild_templates WHERE template_id = $1`, templateID).Scan(
		&row.UUID, &row.OrganizationUUID, &row.WorkspaceUUID, &row.EnvironmentUUID, &row.BuildJobID, &row.APIURL,
		&row.TemplateID, &row.State, &row.UnreferencedReason, &row.UnreferencedAt, &row.NextAttemptAt,
		&row.AttemptCount, &row.CreatedAt, &lastError, &status)
	if err != nil {
		t.Fatalf("read template %s: %v", templateID, err)
	}
	return row, lastError, status
}

func (s gcTestStore) templateCount(t *testing.T, templateID string) int {
	t.Helper()
	var count int
	if err := s.database.QueryRowContext(s.ctx, `SELECT COUNT(*) FROM environment_prebuild_templates WHERE template_id = $1`, templateID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func (s gcTestStore) record(environment, templateID, apiURL string, job int64) PrebuildTemplateRecord {
	return PrebuildTemplateRecord{
		OrganizationUUID: gcTestOrganization, WorkspaceUUID: gcTestWorkspace, EnvironmentUUID: environment,
		BuildJobID: &job, APIURL: apiURL, TemplateID: templateID, RemoteJobID: "job-" + templateID,
	}
}

func (s gcTestStore) tx(t *testing.T, fn func(tx *yourbatis.Tx) error) {
	t.Helper()
	if err := s.store.EnvironmentTransaction(s.ctx, fn); err != nil {
		t.Fatal(err)
	}
}

func (s gcTestStore) pendingDelete(t *testing.T, environment, templateID, apiURL string, unreferencedAgo time.Duration) PrebuildTemplate {
	t.Helper()
	s.tx(t, func(tx *yourbatis.Tx) error {
		return s.store.UpsertPendingDeletePrebuildTemplateTx(s.ctx, tx, s.record(environment, templateID, apiURL, 7), "superseded", time.Now().UTC().Add(-unreferencedAgo))
	})
	row, _, _ := s.template(t, templateID)
	return row
}

func (s gcTestStore) request(template PrebuildTemplate, now time.Time, eligible ...string) TemplateReclamationRequest {
	if len(eligible) == 0 {
		eligible = []string{gcCurrentAPIURL}
	}
	return TemplateReclamationRequest{
		WorkspaceUUID: template.WorkspaceUUID, TemplateUUID: template.UUID, EligibleAPIURLs: eligible, APIURL: gcCurrentAPIURL,
		Cutoff: now.Add(-time.Hour), Now: now, LeaseUntil: now.Add(5 * time.Minute), FenceUntil: now.Add(5 * time.Minute),
		CreatingAfter: now.Add(-10 * time.Minute),
		Deletable: func(id string) bool {
			return strings.HasPrefix(id, "tpl-") && id != "tpl-base"
		},
	}
}

func TestEnvironmentPrebuildTemplateMigrationPostgres(t *testing.T) {
	address := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if address == "" {
		t.Skip("TEST_MIGRATION_DATABASE_URL is not set")
	}
	ctx, database, migrations := newIsolatedMigrationTestDatabase(t, address)
	if _, err := migrations.UpTo(ctx, 188); err != nil {
		t.Fatal(err)
	}
	s := gcTestStore{ctx: ctx, database: database, store: &DB{mapperDB: yourbatis.NewDB(database, yourbatis.DialectPostgres)}}
	s.seedEnvironment(t, gcTestWorkspace, gcActiveEnv, "tpl-active", 11, 11, false, false)
	s.seedEnvironment(t, gcTestWorkspace, gcArchivedEnv, "tpl-archived", 12, 12, true, false)
	s.seedEnvironment(t, gcTestWorkspace, gcDeletedEnv, "tpl-deleted", 13, 13, false, true)
	s.seedEnvironment(t, gcTestWorkspace, gcSharedActiveEnv, "tpl-shared", 14, 14, false, false)
	s.seedEnvironment(t, gcTestWorkspace, gcSharedArchived, "tpl-shared", 15, 15, true, false)
	s.seedEnvironment(t, gcTestWorkspace, gcDefaultEnv, "managed-agent-sandbox", nil, nil, false, false)
	s.seedEnvironment(t, gcTestWorkspace, gcCustomBaseEnv, "tpl-base", nil, 17, false, false)
	if _, err := migrations.UpTo(ctx, 189); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		template, state, reason, env string
		unreferenced                 bool
	}{
		{"tpl-active", PrebuildTemplateActive, "", gcActiveEnv, false},
		{"tpl-archived", PrebuildTemplatePendingDelete, "environment_archived", gcArchivedEnv, true},
		{"tpl-deleted", PrebuildTemplatePendingDelete, "environment_deleted", gcDeletedEnv, true},
		{"tpl-shared", PrebuildTemplateActive, "", gcSharedActiveEnv, false},
	} {
		row, _, _ := s.template(t, tc.template)
		if row.State != tc.state || row.UnreferencedReason != tc.reason || row.EnvironmentUUID != tc.env ||
			row.APIURL != "" || (row.UnreferencedAt != nil) != tc.unreferenced || row.BuildJobID == nil {
			t.Fatalf("backfilled %s = %+v", tc.template, row)
		}
		if row.CreatedAt.After(time.Now().Add(-2 * time.Hour)) {
			t.Fatalf("backfilled %s created_at = %s, want environment updated_at", tc.template, row.CreatedAt)
		}
	}
	for _, template := range []string{"managed-agent-sandbox", "tpl-base"} {
		if s.templateCount(t, template) != 0 {
			t.Fatalf("backfill tracked base template %s", template)
		}
	}
	var foreignKeys int
	if err := database.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM pg_constraint c JOIN pg_class r ON r.oid = c.conrelid
		WHERE c.contype = 'f' AND r.relname = 'environment_prebuild_templates'`).Scan(&foreignKeys); err != nil || foreignKeys != 0 {
		t.Fatalf("foreign keys = %d, %v", foreignKeys, err)
	}
	if _, err := migrations.DownTo(ctx, 188); err != nil {
		t.Fatal(err)
	}
	var exists bool
	if err := database.QueryRowContext(ctx, `SELECT to_regclass('environment_prebuild_templates') IS NOT NULL`).Scan(&exists); err != nil || exists {
		t.Fatalf("down migration kept the ledger table: %v %v", exists, err)
	}
	for _, index := range []string{"environments_resolved_template_v1_idx", "environment_sandboxes_template_live_v1_idx"} {
		if err := database.QueryRowContext(ctx, `SELECT to_regclass($1) IS NOT NULL`, index).Scan(&exists); err != nil || exists {
			t.Fatalf("down migration kept index %s: %v", index, err)
		}
	}
}

func TestEnvironmentPrebuildTemplateUpsertGuardsPostgres(t *testing.T) {
	s := newGCTestStore(t)
	now := time.Now().UTC()
	earlier := now.Add(-time.Hour)
	s.tx(t, func(tx *yourbatis.Tx) error {
		if err := s.store.UpsertBuildingPrebuildTemplateTx(s.ctx, tx, s.record(gcActiveEnv, "tpl-build", gcCurrentAPIURL, 1), now); err != nil {
			return err
		}
		return s.store.UpsertBuildingPrebuildTemplateTx(s.ctx, tx, s.record(gcActiveEnv, "tpl-build", gcCurrentAPIURL, 1), now)
	})
	if row, _, _ := s.template(t, "tpl-build"); row.State != PrebuildTemplateBuilding || row.APIURL != gcCurrentAPIURL {
		t.Fatalf("building row = %+v", row)
	}
	s.pendingDelete(t, gcActiveEnv, "tpl-pending", "", time.Hour)
	before, _, _ := s.template(t, "tpl-pending")
	s.tx(t, func(tx *yourbatis.Tx) error {
		if err := s.store.UpsertPendingDeletePrebuildTemplateTx(s.ctx, tx, s.record(gcActiveEnv, "tpl-pending", gcCurrentAPIURL, 1), "spec_unbound", now); err != nil {
			return err
		}
		if err := s.store.UpsertActivePrebuildTemplateTx(s.ctx, tx, s.record(gcActiveEnv, "tpl-pending", gcCurrentAPIURL, 1), now); err != nil {
			return err
		}
		return s.store.UpsertBuildingPrebuildTemplateTx(s.ctx, tx, s.record(gcActiveEnv, "tpl-pending", gcCurrentAPIURL, 1), now)
	})
	after, _, _ := s.template(t, "tpl-pending")
	if after.State != PrebuildTemplatePendingDelete || after.UnreferencedReason != "superseded" ||
		!after.UnreferencedAt.Equal(*before.UnreferencedAt) || after.APIURL != "" {
		t.Fatalf("pending row rewritten: before=%+v after=%+v", before, after)
	}
	for _, state := range []string{PrebuildTemplateDeleting, PrebuildTemplateDeleted, PrebuildTemplateFailed} {
		templateID := "tpl-" + strings.ReplaceAll(state, "_", "-")
		s.pendingDelete(t, gcActiveEnv, templateID, gcCurrentAPIURL, time.Hour)
		s.exec(t, `UPDATE environment_prebuild_templates SET state = $2, attempt_count = 3 WHERE template_id = $1`, templateID, state)
		s.tx(t, func(tx *yourbatis.Tx) error {
			if err := s.store.UpsertPendingDeletePrebuildTemplateTx(s.ctx, tx, s.record(gcActiveEnv, templateID, gcCurrentAPIURL, 1), "spec_unbound", now); err != nil {
				return err
			}
			return s.store.UpsertActivePrebuildTemplateTx(s.ctx, tx, s.record(gcActiveEnv, templateID, gcCurrentAPIURL, 1), now)
		})
		if row, _, _ := s.template(t, templateID); row.State != state || row.AttemptCount != 3 {
			t.Fatalf("%s row resurrected: %+v", state, row)
		}
	}
	s.tx(t, func(tx *yourbatis.Tx) error {
		if err := s.store.UpsertActivePrebuildTemplateTx(s.ctx, tx, s.record(gcActiveEnv, "tpl-build", "https://other.example", 2), earlier); err != nil {
			return err
		}
		return s.store.UpsertActivePrebuildTemplateTx(s.ctx, tx, s.record(gcActiveEnv, "tpl-next", gcCurrentAPIURL, 3), now)
	})
	if row, _, _ := s.template(t, "tpl-build"); row.State != PrebuildTemplateActive || row.APIURL != gcCurrentAPIURL || *row.BuildJobID != 2 {
		t.Fatalf("activated row = %+v", row)
	}
	s.tx(t, func(tx *yourbatis.Tx) error {
		return s.store.MarkEnvironmentPrebuildTemplatesPendingDeleteTx(s.ctx, tx, gcTestWorkspace, gcActiveEnv, "tpl-next", nil, "superseded", now)
	})
	if row, _, _ := s.template(t, "tpl-build"); row.State != PrebuildTemplatePendingDelete || row.UnreferencedReason != "superseded" {
		t.Fatalf("superseded row = %+v", row)
	}
	if row, _, _ := s.template(t, "tpl-next"); row.State != PrebuildTemplateActive {
		t.Fatalf("kept row = %+v", row)
	}
	s.tx(t, func(tx *yourbatis.Tx) error {
		if err := s.store.UpsertBuildingPrebuildTemplateTx(s.ctx, tx, s.record(gcActiveEnv, "tpl-job-8", gcCurrentAPIURL, 8), now); err != nil {
			return err
		}
		if err := s.store.UpsertBuildingPrebuildTemplateTx(s.ctx, tx, s.record(gcActiveEnv, "tpl-job-9", gcCurrentAPIURL, 9), now); err != nil {
			return err
		}
		job := int64(8)
		return s.store.MarkEnvironmentPrebuildTemplatesPendingDeleteTx(s.ctx, tx, gcTestWorkspace, gcActiveEnv, "", &job, "build_superseded", now)
	})
	if row, _, _ := s.template(t, "tpl-job-8"); row.State != PrebuildTemplatePendingDelete || row.UnreferencedReason != "build_superseded" {
		t.Fatalf("job 8 row = %+v", row)
	}
	for _, templateID := range []string{"tpl-job-9", "tpl-next"} {
		if row, _, _ := s.template(t, templateID); row.State == PrebuildTemplatePendingDelete {
			t.Fatalf("job-scoped mark touched %s: %+v", templateID, row)
		}
	}
}

func TestEnvironmentPrebuildTemplateArchiveDeletePostgres(t *testing.T) {
	s := newGCTestStore(t)
	now := time.Now().UTC()
	s.seedEnvironment(t, gcTestWorkspace, gcActiveEnv, "tpl-a", 1, 2, false, false)
	s.seedEnvironment(t, gcTestWorkspace, gcDeletedEnv, "tpl-d", 3, 3, false, false)
	s.tx(t, func(tx *yourbatis.Tx) error {
		for _, write := range []func() error{
			func() error {
				return s.store.UpsertActivePrebuildTemplateTx(s.ctx, tx, s.record(gcActiveEnv, "tpl-a", gcCurrentAPIURL, 1), now)
			},
			func() error {
				return s.store.UpsertBuildingPrebuildTemplateTx(s.ctx, tx, s.record(gcActiveEnv, "tpl-a2", gcCurrentAPIURL, 2), now)
			},
			func() error {
				return s.store.UpsertActivePrebuildTemplateTx(s.ctx, tx, s.record(gcDeletedEnv, "tpl-d", gcCurrentAPIURL, 3), now)
			},
		} {
			if err := write(); err != nil {
				return err
			}
		}
		return nil
	})
	archived, changed, err := s.store.ArchiveEnvironment(s.ctx, gcTestWorkspace, gcExternalID(gcActiveEnv))
	if err != nil || !changed || archived.ArchivedAt == nil {
		t.Fatalf("archive = %+v %v %v", archived, changed, err)
	}
	for _, templateID := range []string{"tpl-a", "tpl-a2"} {
		if row, _, _ := s.template(t, templateID); row.State != PrebuildTemplatePendingDelete || row.UnreferencedReason != "environment_archived" {
			t.Fatalf("archived %s = %+v", templateID, row)
		}
	}
	first, _, _ := s.template(t, "tpl-a")
	if _, changed, err := s.store.ArchiveEnvironment(s.ctx, gcTestWorkspace, archived.ExternalID); err != nil || changed {
		t.Fatalf("repeat archive changed=%v err=%v", changed, err)
	}
	if again, _, _ := s.template(t, "tpl-a"); !again.UnreferencedAt.Equal(*first.UnreferencedAt) {
		t.Fatal("repeat archive reset unreferenced_at")
	}
	if err := s.store.DeleteEnvironment(s.ctx, gcTestWorkspace, gcExternalID(gcDeletedEnv)); err != nil {
		t.Fatal(err)
	}
	if row, _, _ := s.template(t, "tpl-d"); row.State != PrebuildTemplatePendingDelete || row.UnreferencedReason != "environment_deleted" {
		t.Fatalf("deleted env template = %+v", row)
	}
	if _, _, err := s.store.ArchiveEnvironment(s.ctx, gcTestWorkspace, "env_missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing archive error = %v", err)
	}
}

func TestEnvironmentPrebuildTemplateReclamationGuardsPostgres(t *testing.T) {
	s := newGCTestStore(t)
	now := time.Now().UTC()
	t.Run("not due before retention or backoff", func(t *testing.T) {
		fresh := s.pendingDelete(t, gcActiveEnv, "tpl-fresh", gcCurrentAPIURL, time.Minute)
		claim, err := s.store.BeginTemplateReclamation(s.ctx, s.request(fresh, now))
		if err != nil || claim.Outcome != TemplateReclamationNotDue {
			t.Fatalf("fresh claim = %+v %v", claim, err)
		}
		backoff := s.pendingDelete(t, gcActiveEnv, "tpl-backoff", gcCurrentAPIURL, 2*time.Hour)
		s.exec(t, `UPDATE environment_prebuild_templates SET next_attempt_at = NOW() + interval '1 hour' WHERE template_id = 'tpl-backoff'`)
		if claim, err := s.store.BeginTemplateReclamation(s.ctx, s.request(backoff, now)); err != nil || claim.Outcome != TemplateReclamationNotDue {
			t.Fatalf("backoff claim = %+v %v", claim, err)
		}
	})
	t.Run("endpoint isolation", func(t *testing.T) {
		legacy := s.pendingDelete(t, gcActiveEnv, "tpl-legacy", "", 2*time.Hour)
		other := s.pendingDelete(t, gcActiveEnv, "tpl-other", "https://other.example", 2*time.Hour)
		for _, template := range []PrebuildTemplate{legacy, other} {
			if claim, err := s.store.BeginTemplateReclamation(s.ctx, s.request(template, now)); err != nil || claim.Outcome != TemplateReclamationNotDue {
				t.Fatalf("ineligible claim %s = %+v %v", template.TemplateID, claim, err)
			}
		}
		claim, err := s.store.BeginTemplateReclamation(s.ctx, s.request(legacy, now, gcCurrentAPIURL, ""))
		if err != nil || claim.Outcome != TemplateReclamationClaimed || claim.Template.APIURL != gcCurrentAPIURL {
			t.Fatalf("adopted legacy claim = %+v %v", claim, err)
		}
		if row, _, _ := s.template(t, "tpl-legacy"); row.APIURL != gcCurrentAPIURL || row.State != PrebuildTemplateDeleting {
			t.Fatalf("adopted legacy row = %+v", row)
		}
	})
	t.Run("protected template is failed without claim", func(t *testing.T) {
		base := s.pendingDelete(t, gcActiveEnv, "tpl-base", gcCurrentAPIURL, 2*time.Hour)
		claim, err := s.store.BeginTemplateReclamation(s.ctx, s.request(base, now))
		if err != nil || claim.Outcome != TemplateReclamationProtected {
			t.Fatalf("protected claim = %+v %v", claim, err)
		}
		if row, lastError, _ := s.template(t, "tpl-base"); row.State != PrebuildTemplateFailed || lastError != "protected or invalid template id" {
			t.Fatalf("protected row = %+v %q", row, lastError)
		}
	})
	t.Run("active reference restores the row", func(t *testing.T) {
		s.seedEnvironment(t, gcTestWorkspace, gcSharedActiveEnv, "tpl-live", 21, 21, false, false)
		live := s.pendingDelete(t, gcSharedActiveEnv, "tpl-live", gcCurrentAPIURL, 2*time.Hour)
		claim, err := s.store.BeginTemplateReclamation(s.ctx, s.request(live, now))
		if err != nil || claim.Outcome != TemplateReclamationStillReferenced {
			t.Fatalf("live claim = %+v %v", claim, err)
		}
		if row, _, _ := s.template(t, "tpl-live"); row.State != PrebuildTemplateActive || row.UnreferencedAt != nil {
			t.Fatalf("restored row = %+v", row)
		}
	})
	t.Run("cross workspace reference is restored without touching the other tenant", func(t *testing.T) {
		s.seedEnvironment(t, gcOtherWorkspace, gcOtherEnv, "tpl-cross", 22, 22, false, false)
		cross := s.pendingDelete(t, gcActiveEnv, "tpl-cross", gcCurrentAPIURL, 2*time.Hour)
		claim, err := s.store.BeginTemplateReclamation(s.ctx, s.request(cross, now))
		if err != nil || claim.Outcome != TemplateReclamationCrossWorkspaceReference {
			t.Fatalf("cross claim = %+v %v", claim, err)
		}
		var template string
		if err := s.database.QueryRowContext(s.ctx, `SELECT resolved_template FROM environments WHERE uuid = $1`, gcOtherEnv).Scan(&template); err != nil || template != "tpl-cross" {
			t.Fatalf("other workspace environment = %q %v", template, err)
		}
	})
	t.Run("archived reference is cleared without updated_at and fenced", func(t *testing.T) {
		s.seedEnvironment(t, gcTestWorkspace, gcArchivedEnv, "tpl-archived", 31, 32, true, false)
		s.seedEnvironment(t, gcOtherWorkspace, "91000000-0000-0000-0000-000000000019", "tpl-archived", 33, 33, true, false)
		var updatedBefore time.Time
		if err := s.database.QueryRowContext(s.ctx, `SELECT updated_at FROM environments WHERE uuid = $1`, gcArchivedEnv).Scan(&updatedBefore); err != nil {
			t.Fatal(err)
		}
		archived := s.pendingDelete(t, gcArchivedEnv, "tpl-archived", gcCurrentAPIURL, 2*time.Hour)
		claim, err := s.store.BeginTemplateReclamation(s.ctx, s.request(archived, now))
		if err != nil || claim.Outcome != TemplateReclamationArchivedUnbound {
			t.Fatalf("archived claim = %+v %v", claim, err)
		}
		var resolved string
		var resolvedJob, buildJob sql.NullInt64
		var packages sql.NullString
		var updatedAfter time.Time
		if err := s.database.QueryRowContext(s.ctx, `SELECT resolved_template, resolved_build_job_id, build_job_id, resolved_packages::text, updated_at FROM environments WHERE uuid = $1`, gcArchivedEnv).
			Scan(&resolved, &resolvedJob, &buildJob, &packages, &updatedAfter); err != nil {
			t.Fatal(err)
		}
		if resolved != "" || resolvedJob.Valid || buildJob.Valid || packages.Valid || !updatedAfter.Equal(updatedBefore) {
			t.Fatalf("archived env after clear = %q %+v %+v %+v updated %s -> %s", resolved, resolvedJob, buildJob, packages, updatedBefore, updatedAfter)
		}
		var otherTemplate string
		if err := s.database.QueryRowContext(s.ctx, `SELECT resolved_template FROM environments WHERE uuid = '91000000-0000-0000-0000-000000000019'`).Scan(&otherTemplate); err != nil || otherTemplate != "tpl-archived" {
			t.Fatalf("other workspace archived env = %q %v", otherTemplate, err)
		}
		fenced, _, _ := s.template(t, "tpl-archived")
		if fenced.State != PrebuildTemplatePendingDelete || fenced.NextAttemptAt == nil || fenced.NextAttemptAt.Sub(now) < 4*time.Minute {
			t.Fatalf("fenced row = %+v", fenced)
		}
		if claim, err := s.store.BeginTemplateReclamation(s.ctx, s.request(fenced, now)); err != nil || claim.Outcome != TemplateReclamationNotDue {
			t.Fatalf("claim inside fence = %+v %v", claim, err)
		}
		later := now.Add(6 * time.Minute)
		if claim, err := s.store.BeginTemplateReclamation(s.ctx, s.request(fenced, later)); err != nil || claim.Outcome != TemplateReclamationClaimed {
			t.Fatalf("claim after fence = %+v %v", claim, err)
		}
	})
	t.Run("blocking sandbox guard", func(t *testing.T) {
		s.exec(t, `INSERT INTO environment_work (uuid, external_id, organization_uuid, workspace_uuid, environment_uuid, environment_external_id, session_uuid, state)
			VALUES ('91000000-0000-0000-0000-000000000101', 'work_live', $1, $2, $3, 'env_live', '91000000-0000-0000-0000-000000000111', 'active'),
			       ('91000000-0000-0000-0000-000000000102', 'work_done', $1, $2, $3, 'env_live', '91000000-0000-0000-0000-000000000112', 'stopped')`, gcTestOrganization, gcTestWorkspace, gcActiveEnv)
		seedSandbox := func(uuid, template, state, work string, age time.Duration) {
			var workUUID any
			if work != "" {
				workUUID = work
			}
			s.exec(t, `INSERT INTO environment_sandboxes (uuid, external_id, organization_uuid, workspace_uuid, environment_uuid, environment_external_id, work_uuid, provider, template, state, created_at)
				VALUES ($1, $9, $2, $3, $4, 'env_live', $5, 'e2b', $6, $7, NOW() - make_interval(secs => $8))`,
				uuid, gcTestOrganization, gcTestWorkspace, gcActiveEnv, workUUID, template, state, age.Seconds(), "sbx_"+uuid[24:])
		}
		seedSandbox("91000000-0000-0000-0000-000000000201", "tpl-creating", "creating", "", time.Minute)
		seedSandbox("91000000-0000-0000-0000-000000000202", "tpl-running", "running", "91000000-0000-0000-0000-000000000101", time.Hour)
		seedSandbox("91000000-0000-0000-0000-000000000205", "tpl-paused", "paused", "91000000-0000-0000-0000-000000000101", time.Hour)
		seedSandbox("91000000-0000-0000-0000-000000000203", "tpl-stale", "running", "91000000-0000-0000-0000-000000000102", time.Hour)
		seedSandbox("91000000-0000-0000-0000-000000000204", "tpl-old-creating", "creating", "", time.Hour)
		seedPoolEntry := func(providerID, template, state string) {
			s.exec(t, `INSERT INTO environment_sandbox_pool (organization_uuid, workspace_uuid, environment_uuid, template, network_policy_hash, provider_sandbox_id, state)
				VALUES ($1, $2, $3, $4, 'pool-hash', $5, $6)`,
				gcTestOrganization, gcTestWorkspace, gcActiveEnv, template, providerID, state)
		}
		seedPoolEntry("prov-pool-leased", "tpl-pool-leased", "leased")
		seedPoolEntry("prov-pool-idle", "tpl-pool-idle", "idle_paused")
		seedPoolEntry("prov-pool-draining", "tpl-pool-draining", "draining")
		seedPoolEntry("prov-pool-destroyed", "tpl-pool-destroyed", "destroyed")
		for _, tc := range []struct {
			template string
			want     TemplateReclamationOutcome
		}{
			{"tpl-creating", TemplateReclamationBlockingSandbox},
			{"tpl-running", TemplateReclamationBlockingSandbox},
			{"tpl-paused", TemplateReclamationBlockingSandbox},
			{"tpl-pool-leased", TemplateReclamationBlockingSandbox},
			{"tpl-pool-idle", TemplateReclamationBlockingSandbox},
			{"tpl-pool-draining", TemplateReclamationBlockingSandbox},
			{"tpl-pool-destroyed", TemplateReclamationClaimed},
			{"tpl-stale", TemplateReclamationClaimed},
			{"tpl-old-creating", TemplateReclamationClaimed},
		} {
			row := s.pendingDelete(t, gcActiveEnv, tc.template, gcCurrentAPIURL, 2*time.Hour)
			claim, err := s.store.BeginTemplateReclamation(s.ctx, s.request(row, now))
			if err != nil || claim.Outcome != tc.want {
				t.Fatalf("%s claim = %+v %v, want %s", tc.template, claim, err, tc.want)
			}
		}
	})
	t.Run("lease and attempt fencing", func(t *testing.T) {
		row := s.pendingDelete(t, gcActiveEnv, "tpl-lease", gcCurrentAPIURL, 2*time.Hour)
		first, err := s.store.BeginTemplateReclamation(s.ctx, s.request(row, now))
		if err != nil || first.Outcome != TemplateReclamationClaimed || first.Template.AttemptCount != 1 || first.Template.State != PrebuildTemplateDeleting {
			t.Fatalf("first claim = %+v %v", first, err)
		}
		if duplicate, err := s.store.BeginTemplateReclamation(s.ctx, s.request(row, now.Add(time.Minute))); err != nil || duplicate.Outcome != TemplateReclamationNotDue {
			t.Fatalf("duplicate claim inside lease = %+v %v", duplicate, err)
		}
		second, err := s.store.BeginTemplateReclamation(s.ctx, s.request(row, now.Add(6*time.Minute)))
		if err != nil || second.Outcome != TemplateReclamationClaimed || second.Template.AttemptCount != 2 {
			t.Fatalf("expired lease reclaim = %+v %v", second, err)
		}
		status := 204
		if finished, err := s.store.FinishTemplateReclamation(s.ctx, first.Template, TemplateReclamationResult{State: PrebuildTemplateDeleted, HTTPStatus: &status, Now: now}); err != nil || finished {
			t.Fatalf("stale finish = %v %v", finished, err)
		}
		next := now.Add(10 * time.Minute)
		conflict := 409
		if finished, err := s.store.FinishTemplateReclamation(s.ctx, second.Template, TemplateReclamationResult{State: PrebuildTemplatePendingDelete, NextAttemptAt: &next, HTTPStatus: &conflict, LastError: "provider returned HTTP 409", Now: now}); err != nil || !finished {
			t.Fatalf("defer finish = %v %v", finished, err)
		}
		deferred, lastError, _ := s.template(t, "tpl-lease")
		if deferred.State != PrebuildTemplatePendingDelete || !deferred.NextAttemptAt.Equal(next) || lastError != "provider returned HTTP 409" {
			t.Fatalf("deferred row = %+v %q", deferred, lastError)
		}
		third, err := s.store.BeginTemplateReclamation(s.ctx, s.request(deferred, next))
		if err != nil || third.Outcome != TemplateReclamationClaimed || third.Template.AttemptCount != 3 {
			t.Fatalf("third claim = %+v %v", third, err)
		}
		absent := 404
		if finished, err := s.store.FinishTemplateReclamation(s.ctx, third.Template, TemplateReclamationResult{State: PrebuildTemplateDeleted, HTTPStatus: &absent, LastError: "provider returned HTTP 404", Now: next}); err != nil || !finished {
			t.Fatalf("absent finish = %v %v", finished, err)
		}
		var deletedAt sql.NullTime
		var lastStatus sql.NullInt64
		if err := s.database.QueryRowContext(s.ctx, `SELECT deleted_at, last_http_status FROM environment_prebuild_templates WHERE template_id = 'tpl-lease'`).Scan(&deletedAt, &lastStatus); err != nil ||
			!deletedAt.Valid || lastStatus.Int64 != 404 {
			t.Fatalf("absent row deleted_at=%+v status=%+v err=%v", deletedAt, lastStatus, err)
		}
	})
	t.Run("missing row", func(t *testing.T) {
		claim, err := s.store.BeginTemplateReclamation(s.ctx, s.request(PrebuildTemplate{WorkspaceUUID: gcTestWorkspace, UUID: "91000000-0000-0000-0000-00000000ffff"}, now))
		if err != nil || claim.Outcome != TemplateReclamationMissing {
			t.Fatalf("missing claim = %+v %v", claim, err)
		}
	})
}

func TestEnvironmentPrebuildTemplateSweepReconciliationPostgres(t *testing.T) {
	s := newGCTestStore(t)
	now := time.Now().UTC()
	s.seedEnvironment(t, gcTestWorkspace, gcActiveEnv, "tpl-new", 2, 2, false, false)
	s.seedEnvironment(t, gcTestWorkspace, gcArchivedEnv, "tpl-archived-untracked", 5, 5, true, false)
	s.seedEnvironment(t, gcTestWorkspace, gcSharedActiveEnv, "tpl-kept", 6, 9, false, false)
	s.tx(t, func(tx *yourbatis.Tx) error {
		for _, write := range []func() error{
			func() error {
				return s.store.UpsertActivePrebuildTemplateTx(s.ctx, tx, s.record(gcActiveEnv, "tpl-old", gcCurrentAPIURL, 1), now)
			},
			func() error {
				return s.store.UpsertActivePrebuildTemplateTx(s.ctx, tx, s.record(gcSharedActiveEnv, "tpl-kept", gcCurrentAPIURL, 6), now)
			},
			func() error {
				return s.store.UpsertBuildingPrebuildTemplateTx(s.ctx, tx, s.record(gcSharedActiveEnv, "tpl-building-current", gcCurrentAPIURL, 9), now)
			},
			func() error {
				return s.store.UpsertBuildingPrebuildTemplateTx(s.ctx, tx, s.record(gcSharedActiveEnv, "tpl-building-old", gcCurrentAPIURL, 8), now)
			},
		} {
			if err := write(); err != nil {
				return err
			}
		}
		return nil
	})
	result, err := s.store.ReconcilePrebuildTemplates(s.ctx, 20, now)
	if err != nil || result.Adopted != 2 || result.OrphanedActive != 1 || result.OrphanedBuilding != 1 {
		t.Fatalf("reconcile = %+v %v", result, err)
	}
	for _, tc := range []struct{ template, state, reason, apiURL string }{
		{"tpl-old", PrebuildTemplatePendingDelete, "unbound_orphaned", gcCurrentAPIURL},
		{"tpl-new", PrebuildTemplateActive, "", ""},
		{"tpl-archived-untracked", PrebuildTemplatePendingDelete, "environment_archived", ""},
		{"tpl-kept", PrebuildTemplateActive, "", gcCurrentAPIURL},
		{"tpl-building-current", PrebuildTemplateBuilding, "", gcCurrentAPIURL},
		{"tpl-building-old", PrebuildTemplatePendingDelete, "build_orphaned", gcCurrentAPIURL},
	} {
		if row, _, _ := s.template(t, tc.template); row.State != tc.state || row.UnreferencedReason != tc.reason || row.APIURL != tc.apiURL {
			t.Fatalf("%s = %+v", tc.template, row)
		}
	}
	again, err := s.store.ReconcilePrebuildTemplates(s.ctx, 20, now)
	if err != nil || again != (PrebuildTemplateReconciliation{}) {
		t.Fatalf("second reconcile = %+v %v", again, err)
	}
	s.exec(t, `UPDATE environment_prebuild_templates SET created_at = NOW() - interval '3 hours' WHERE template_id = 'tpl-building-current'`)
	stale, err := s.store.ListStaleBuildingPrebuildTemplates(s.ctx, now.Add(-2*time.Hour), 20)
	if err != nil || len(stale) != 1 || stale[0].TemplateID != "tpl-building-current" {
		t.Fatalf("stale building = %+v %v", stale, err)
	}
	if changed, err := s.store.MarkStaleBuildingPrebuildTemplateOrphaned(s.ctx, stale[0], now); err != nil || !changed {
		t.Fatalf("mark stale = %v %v", changed, err)
	}
	s.exec(t, `UPDATE environment_prebuild_templates SET unreferenced_at = NOW() - interval '8 days' WHERE template_id = 'tpl-old'`)
	s.pendingDelete(t, gcActiveEnv, "tpl-aged-legacy", "", 9*24*time.Hour)
	s.pendingDelete(t, gcActiveEnv, "tpl-aged-other", "https://other.example", 10*24*time.Hour)
	agedBefore := now.Add(-7 * 24 * time.Hour)
	if aged, err := s.store.CountAgedPendingPrebuildTemplates(s.ctx, []string{gcCurrentAPIURL}, agedBefore); err != nil || aged.Count != 1 || aged.OldestAgedAt == nil {
		t.Fatalf("eligible aged backlog = %+v %v", aged, err)
	}
	if aged, err := s.store.CountAgedPendingPrebuildTemplates(s.ctx, []string{gcCurrentAPIURL, ""}, agedBefore); err != nil || aged.Count != 2 {
		t.Fatalf("aged backlog with legacy adoption = %+v %v", aged, err)
	}
	if aged, err := s.store.CountAgedPendingPrebuildTemplates(s.ctx, []string{"https://unused.example"}, agedBefore); err != nil || aged.Count != 0 || aged.OldestAgedAt != nil {
		t.Fatalf("ineligible aged backlog = %+v %v", aged, err)
	}
	if empty, err := s.store.ListDuePrebuildTemplates(s.ctx, PrebuildTemplateDueQuery{Cutoff: now, Now: now, Limit: 20}); err != nil || len(empty) != 0 {
		t.Fatalf("empty eligible due = %+v %v", empty, err)
	}
	due, err := s.store.ListDuePrebuildTemplates(s.ctx, PrebuildTemplateDueQuery{EligibleAPIURLs: []string{gcCurrentAPIURL}, Cutoff: now.Add(-time.Hour), Now: now, Limit: 20})
	if err != nil || len(due) != 1 || due[0].TemplateID != "tpl-old" {
		t.Fatalf("due = %+v %v", due, err)
	}
	withLegacy, err := s.store.ListDuePrebuildTemplates(s.ctx, PrebuildTemplateDueQuery{EligibleAPIURLs: []string{gcCurrentAPIURL, ""}, Cutoff: now.Add(-time.Hour), Now: now, Limit: 20})
	if err != nil || len(withLegacy) != 3 || withLegacy[0].TemplateID != "tpl-aged-legacy" || withLegacy[1].TemplateID != "tpl-old" || withLegacy[2].TemplateID != "tpl-archived-untracked" {
		t.Fatalf("due with legacy rows = %+v %v", withLegacy, err)
	}
}

func TestEnvironmentPrebuildTemplateReferenceIndexesPostgres(t *testing.T) {
	s := newGCTestStore(t)
	conn, err := s.database.Conn(s.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(s.ctx, `SET enable_seqscan = off`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		bound   yourbatis.BoundSQL
		indexes []string
	}{
		{"active reference", buildEnvironmentMapperExistsActiveByResolvedTemplate(yourbatis.DialectPostgres, "tpl-x"), []string{"environments_resolved_template_v1_idx"}},
		{"blocking sandbox", buildEnvironmentPrebuildTemplateMapperExistsBlockingSandbox(yourbatis.DialectPostgres, "tpl-x", time.Now()), []string{"environment_sandboxes_template_live_v2_idx", "environment_sandbox_pool_template_live_v1_idx"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := conn.ExecContext(s.ctx, `PREPARE gc_plan AS `+tc.bound.SQL); err != nil {
				t.Fatal(err)
			}
			defer func() { _, _ = conn.ExecContext(s.ctx, `DEALLOCATE gc_plan`) }()
			if _, err := conn.ExecContext(s.ctx, `SET plan_cache_mode = force_generic_plan`); err != nil {
				t.Fatal(err)
			}
			defer func() { _, _ = conn.ExecContext(s.ctx, `RESET plan_cache_mode`) }()
			literals := make([]string, len(tc.bound.Args))
			for i, arg := range tc.bound.Args {
				literals[i] = gcSQLLiteral(arg.Value)
			}
			rows, err := conn.QueryContext(s.ctx, `EXPLAIN EXECUTE gc_plan(`+strings.Join(literals, ",")+`)`)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			var plan strings.Builder
			for rows.Next() {
				var line string
				if err := rows.Scan(&line); err != nil {
					t.Fatal(err)
				}
				plan.WriteString(line + "\n")
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			for _, index := range tc.indexes {
				if !strings.Contains(plan.String(), index) {
					t.Fatalf("generic plan does not use %s:\n%s", index, plan.String())
				}
			}
		})
	}
}

func gcSQLLiteral(value any) string {
	switch typed := value.(type) {
	case time.Time:
		return "'" + typed.UTC().Format(time.RFC3339Nano) + "'"
	case int:
		return strconv.Itoa(typed)
	default:
		return "'" + strings.ReplaceAll(typed.(string), "'", "''") + "'"
	}
}

func TestEnvironmentPrebuildTemplateConcurrentLockOrderPostgres(t *testing.T) {
	s := newGCTestStore(t)
	now := time.Now().UTC()
	const environments = 6
	ids := make([]string, environments)
	for i := range environments {
		ids[i] = "91000000-0000-0000-0000-0000000003" + string(rune('0'+i/10)) + string(rune('0'+i%10))
		s.seedEnvironment(t, gcTestWorkspace, ids[i], "tpl-race-"+string(rune('a'+i)), i+1, i+1, false, false)
		s.pendingDelete(t, ids[i], "tpl-race-gc-"+string(rune('a'+i)), gcCurrentAPIURL, 2*time.Hour)
		s.exec(t, `UPDATE environment_prebuild_templates SET environment_uuid = $1 WHERE template_id = $2`, ids[i], "tpl-race-gc-"+string(rune('a'+i)))
		s.exec(t, `UPDATE environments SET resolved_template = $2 WHERE uuid = $1`, ids[i], "tpl-race-gc-"+string(rune('a'+i)))
	}
	var wg sync.WaitGroup
	errs := make(chan error, environments*3)
	for i := range environments {
		template, _, _ := s.template(t, "tpl-race-gc-"+string(rune('a'+i)))
		externalID := gcExternalID(ids[i])
		wg.Add(3)
		go func() {
			defer wg.Done()
			_, err := s.store.BeginTemplateReclamation(s.ctx, s.request(template, now))
			errs <- err
		}()
		go func() {
			defer wg.Done()
			_, _, err := s.store.ArchiveEnvironment(s.ctx, gcTestWorkspace, externalID)
			errs <- err
		}()
		go func(job int64) {
			defer wg.Done()
			errs <- s.store.EnvironmentTransaction(s.ctx, func(tx *yourbatis.Tx) error {
				env, found, err := s.store.LockEnvironmentByUUIDIncludingDeletedTx(s.ctx, tx, gcTestWorkspace, ids[i])
				if err != nil || !found {
					return err
				}
				return s.store.MarkEnvironmentPrebuildTemplatesPendingDeleteTx(s.ctx, tx, env.WorkspaceUUID, env.UUID, "", &job, "build_superseded", now)
			})
		}(int64(i + 1))
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent ledger transaction failed: %v", err)
		}
	}
	for i := range environments {
		row, _, _ := s.template(t, "tpl-race-gc-"+string(rune('a'+i)))
		if row.State != PrebuildTemplateActive && row.State != PrebuildTemplatePendingDelete {
			t.Fatalf("race row %d = %+v", i, row)
		}
	}
}
