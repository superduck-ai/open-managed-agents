//go:build integration

package db

import (
	"context"
	"database/sql"
	"errors"
	"testing"
)

const (
	gitLeaseEnvironment = "54000000-0000-0000-0000-000000000003"
	gitLeaseWork        = "54000000-0000-0000-0000-000000000006"
	gitLeaseSandbox     = "54000000-0000-0000-0000-000000000007"
	gitLeaseSession     = "53000000-0000-0000-0001-000000000001"
)

func seedGitLease(t *testing.T) (context.Context, *sql.DB, *DB) {
	t.Helper()
	ctx, database, store := newCodeSessionClaimTestStore(t)
	seedClaimCodeSession(t, ctx, database, 1, "nats", "running")
	seedClaimCodeSession(t, ctx, database, 2, "nats", "running")
	execClaimTest(t, ctx, database, `insert into environments (uuid, external_id, organization_uuid, workspace_uuid, name, config)
		values ($1, 'env_lease', $2, $3, 'lease', '{"type":"cloud"}')`, gitLeaseEnvironment, claimTestOrganization, claimTestWorkspace)
	execClaimTest(t, ctx, database, `insert into environment_work (uuid, external_id, organization_uuid, workspace_uuid, environment_uuid, environment_external_id, session_uuid, state)
		values ($1, 'work_lease', $2, $3, $4, 'env_lease', $5, 'active')`,
		gitLeaseWork, claimTestOrganization, claimTestWorkspace, gitLeaseEnvironment, gitLeaseSession)
	execClaimTest(t, ctx, database, `insert into environment_sandboxes (uuid, external_id, organization_uuid, workspace_uuid, environment_uuid, environment_external_id, work_uuid, work_external_id, provider, template, state)
		values ($1, 'envsbx_lease', $2, $3, $4, 'env_lease', $5, 'work_lease', 'e2b', 'template', 'creating')`,
		gitLeaseSandbox, claimTestOrganization, claimTestWorkspace, gitLeaseEnvironment, gitLeaseWork)
	return ctx, database, store
}

func TestGitLeaseScopePostgresFollowsRevocation(t *testing.T) {
	ctx, database, store := seedGitLease(t)
	scope := func() error {
		_, err := store.GetGitLeaseScope(ctx, claimTestOrganization, claimTestWorkspace, "sesn_claim_1", gitLeaseSandbox)
		return err
	}
	for name, change := range map[string][2]string{
		"sandbox stopped":     {`update environment_sandboxes set state = 'stopped'`, `update environment_sandboxes set state = 'running'`},
		"sandbox failed":      {`update environment_sandboxes set state = 'failed'`, `update environment_sandboxes set state = 'running'`},
		"session terminated":  {`update sessions set status = 'terminated'`, `update sessions set status = 'running'`},
		"session archived":    {`update sessions set archived_at = now()`, `update sessions set archived_at = null`},
		"session deleted":     {`update sessions set deleted_at = now()`, `update sessions set deleted_at = null`},
		"environment deleted": {`update environments set deleted_at = now()`, `update environments set deleted_at = null`},
	} {
		if err := scope(); err != nil {
			t.Fatalf("before %s: %v", name, err)
		}
		execClaimTest(t, ctx, database, change[0])
		if err := scope(); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: error = %v, want ErrNotFound", name, err)
		}
		execClaimTest(t, ctx, database, change[1])
	}
}

func TestGitLeaseScopePostgresIsBoundToTheSessionAndTenant(t *testing.T) {
	ctx, _, store := seedGitLease(t)
	const other = "54000000-0000-0000-0000-0000000000ff"
	for name, args := range map[string][4]string{
		"another session":      {claimTestOrganization, claimTestWorkspace, "sesn_claim_2", gitLeaseSandbox},
		"another sandbox":      {claimTestOrganization, claimTestWorkspace, "sesn_claim_1", other},
		"another workspace":    {claimTestOrganization, other, "sesn_claim_1", gitLeaseSandbox},
		"another organization": {other, claimTestWorkspace, "sesn_claim_1", gitLeaseSandbox},
	} {
		if _, err := store.GetGitLeaseScope(ctx, args[0], args[1], args[2], args[3]); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: error = %v, want ErrNotFound", name, err)
		}
	}
	scope, err := store.GetGitLeaseScope(ctx, claimTestOrganization, claimTestWorkspace, "sesn_claim_1", gitLeaseSandbox)
	if err != nil {
		t.Fatal(err)
	}
	if scope.EnvironmentExternalID != "env_lease" || string(scope.EnvironmentConfig) != `{"type": "cloud"}` || string(scope.AgentSnapshot) != "{}" {
		t.Errorf("scope = %+v", scope)
	}
}
