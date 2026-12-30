//go:build integration

package environments

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"database/sql"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
)

func TestSandboxPreparationKeepsCreatingLease(t *testing.T) {
	database := preparationTestDatabase(t)
	work := preparationTestWork(t, database)
	provider := &preparationTestProvider{ttl: 300 * time.Millisecond, delay: 800 * time.Millisecond}
	cfg := config.Config{}
	cfg.E2B.SandboxTimeout = provider.ttl
	cfg.EnvironmentPackages.PIP.IndexURL = "https://packages.example/simple"
	runner := &Runner{db: database, provider: provider, cfg: cfg, logger: logging.LoggerOrDefault(nil)}
	env := db.Environment{UUID: work.EnvironmentUUID, ExternalID: work.EnvironmentExternalID, Config: []byte(`{}`)}
	ctx, run := startRunnerRun(t.Context(), work)
	defer run.end(ctx, nil)
	if _, _, _, err := runner.createEnvironmentSandboxWithResult(ctx, run, env, &work, nil); err != nil {
		t.Fatal(err)
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if provider.expired || provider.renewals < 2 {
		t.Fatalf("creating preparation lost provider lease: expired=%v renewals=%d", provider.expired, provider.renewals)
	}
}

type preparationTestProvider struct {
	e2bruntime.Provider
	mu         sync.Mutex
	ttl, delay time.Duration
	expires    time.Time
	expired    bool
	renewals   int
	kills      []string
	killErr    error
	onCreate   func()
	onKill     func(context.Context, string) error
}

func (p *preparationTestProvider) Resolve(db.Environment, *db.EnvironmentWork) (e2bruntime.Resolution, error) {
	return e2bruntime.Resolution{Timeout: p.ttl}, nil
}
func (p *preparationTestProvider) Create(context.Context, db.Environment, *db.EnvironmentWork, e2bruntime.Resolution) (e2bruntime.Sandbox, error) {
	if p.onCreate != nil {
		p.onCreate()
	}
	p.expires = time.Now().Add(p.ttl)
	return e2bruntime.Sandbox{ID: "preparation-fixture"}, nil
}
func (p *preparationTestProvider) RunCommand(ctx context.Context, _ string, _ e2bruntime.CommandRequest) (e2bruntime.CommandResult, error) {
	timer := time.NewTimer(p.delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return e2bruntime.CommandResult{}, ctx.Err()
	case <-timer.C:
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.expired = time.Now().After(p.expires)
	if p.expired {
		return e2bruntime.CommandResult{}, errors.New("provider lease expired while creating")
	}
	return e2bruntime.CommandResult{}, nil
}
func (p *preparationTestProvider) SetTimeout(_ context.Context, id string, ttl time.Duration) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if id != "preparation-fixture" || ttl != p.ttl {
		return fmt.Errorf("unexpected provider renewal %q %s", id, ttl)
	}
	if time.Now().After(p.expires) {
		p.expired = true
		return errors.New("expired provider")
	}
	p.expires = time.Now().Add(ttl)
	p.renewals++
	return nil
}
func (p *preparationTestProvider) Pause(context.Context, string) error {
	return nil
}
func (p *preparationTestProvider) Kill(ctx context.Context, id string) error {
	p.mu.Lock()
	p.kills = append(p.kills, id)
	onKill := p.onKill
	killErr := p.killErr
	p.mu.Unlock()
	if onKill != nil {
		return onKill(ctx, id)
	}
	return killErr
}

func preparationTestDatabase(t testing.TB) *db.DB {
	t.Helper()
	dsn := os.Getenv("TEST_RUNTIME_DATABASE_URL")
	if dsn == "" {
		cfg, err := config.Load()
		if err != nil {
			t.Fatal(err)
		}
		dsn = cfg.Database.URL
	}
	admin, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := "pr511_preparation_" + strings.ReplaceAll(uuid.NewV4().String(), "-", "")
	if _, err := admin.Exec(t.Context(), "CREATE SCHEMA "+schema); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		defer admin.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Errorf("cleanup isolated schema: %v", err)
		}
	})
	parsed, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	cfg := config.Config{}
	cfg.Database.URL = parsed.String()
	database, err := db.OpenExisting(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(database.Close)
	if err := database.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	return database
}
func preparationTestWork(t *testing.T, database *db.DB) db.EnvironmentWork {
	t.Helper()
	org, workspace, environment, session := uuid.NewV4().String(), uuid.NewV4().String(), uuid.NewV4().String(), uuid.NewV4().String()
	_, err := database.SQLDB().ExecContext(t.Context(), `INSERT INTO sessions(uuid,external_id,organization_uuid,workspace_uuid,created_by_api_key_uuid,environment_uuid,environment_external_id,agent_uuid,agent_external_id,agent_version,agent_snapshot) VALUES($1,'sesn_preparation',$2,$3,$4,$5,'env_preparation',$6,'agent_preparation',1,'{}')`, session, org, workspace, uuid.NewV4().String(), environment, uuid.NewV4().String())
	if err != nil {
		t.Fatal(err)
	}
	work, err := database.CreateEnvironmentWork(t.Context(), db.EnvironmentWork{UUID: uuid.NewV4().String(), ExternalID: "work_preparation", OrganizationUUID: org, WorkspaceUUID: workspace, EnvironmentUUID: environment, EnvironmentExternalID: "env_preparation", SessionUUID: session, State: "active", Metadata: []byte(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	return work
}

func TestSandboxPreparationDoesNotRenewTerminalOwners(t *testing.T) {
	for _, state := range []string{"failed", "stopped", "stopping", "work stopped", "session terminated", "session archived", "replaced"} {
		t.Run(state, func(t *testing.T) {
			database := preparationTestDatabase(t)
			work := preparationTestWork(t, database)
			provider := &preparationTestProvider{ttl: time.Minute, expires: time.Now().Add(time.Minute)}
			runner := &Runner{db: database, provider: provider}
			record := preparationTestSandbox(t, database, work)
			switch state {
			case "work stopped":
				if _, err := database.StopEnvironmentWork(t.Context(), work.WorkspaceUUID, work.EnvironmentExternalID, work.ExternalID, true); err != nil {
					t.Fatal(err)
				}
			case "session terminated":
				if _, err := database.SQLDB().ExecContext(t.Context(), `UPDATE sessions SET status='terminated' WHERE uuid=$1`, work.SessionUUID); err != nil {
					t.Fatal(err)
				}
			case "session archived":
				if _, err := database.SQLDB().ExecContext(t.Context(), `UPDATE sessions SET archived_at=NOW() WHERE uuid=$1`, work.SessionUUID); err != nil {
					t.Fatal(err)
				}
			case "replaced":
				if err := database.UpdateEnvironmentSandboxState(t.Context(), work.WorkspaceUUID, record.ExternalID, "failed", nil, nil, nil); err != nil {
					t.Fatal(err)
				}
				preparationTestSandbox(t, database, work)
			default:
				if err := database.UpdateEnvironmentSandboxState(t.Context(), work.WorkspaceUUID, record.ExternalID, state, nil, nil, nil); err != nil {
					t.Fatal(err)
				}
			}
			err := runner.checkSandboxPreparation(t.Context(), record, work, "preparation-fixture")
			if !errors.Is(err, db.ErrInvalidState) || provider.renewals != 0 {
				t.Fatalf("terminal owner renewed: error=%v renewals=%d", err, provider.renewals)
			}
		})
	}
}

func TestSandboxPreparationCanceledOwnerStillPersistsCleanup(t *testing.T) {
	database := preparationTestDatabase(t)
	work := preparationTestWork(t, database)
	record := preparationTestSandbox(t, database, work)
	provider := &preparationTestProvider{}
	runner := &Runner{db: database, provider: provider, logger: logging.LoggerOrDefault(nil)}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	runner.failCreatedSandbox(ctx, record, &work, "preparation-fixture", context.Canceled)
	var state string
	if err := database.SQLDB().QueryRowContext(t.Context(), `SELECT state FROM environment_sandboxes WHERE uuid=$1`, record.UUID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "failed" {
		t.Fatalf("canceled cleanup left sandbox %s", state)
	}
	current, err := database.GetEnvironmentWork(t.Context(), work.WorkspaceUUID, work.EnvironmentExternalID, work.ExternalID)
	if err != nil || current.State != "stopped" {
		t.Fatalf("canceled cleanup left work %s: %v", current.State, err)
	}
}

func preparationTestSandbox(t *testing.T, database *db.DB, work db.EnvironmentWork) db.EnvironmentSandbox {
	t.Helper()
	providerID := "preparation-fixture"
	return createPreparationRecord(t, database, work, &providerID)
}

func createPreparationRecord(t *testing.T, database *db.DB, work db.EnvironmentWork, providerID *string) db.EnvironmentSandbox {
	t.Helper()
	record, err := database.CreateEnvironmentSandbox(t.Context(), db.EnvironmentSandbox{UUID: uuid.NewV4().String(), ExternalID: "envsbx_" + uuid.NewV4().String(), OrganizationUUID: work.OrganizationUUID, WorkspaceUUID: work.WorkspaceUUID, EnvironmentUUID: work.EnvironmentUUID, EnvironmentExternalID: work.EnvironmentExternalID, WorkUUID: &work.UUID, WorkExternalID: &work.ExternalID, Provider: "e2b", Template: "fixture", ProviderSandboxID: providerID, State: "creating", Metadata: []byte(`{}`), CreatedAt: time.Now().UTC()})
	if err != nil {
		t.Fatal(err)
	}
	return record
}

func TestSandboxPreparationOldCleanupDoesNotStopReplacement(t *testing.T) {
	for _, sameProvider := range []bool{false, true} {
		t.Run(fmt.Sprintf("shared_provider_%t", sameProvider), func(t *testing.T) {
			database := preparationTestDatabase(t)
			work := preparationTestWork(t, database)
			record := preparationTestSandbox(t, database, work)
			replacementUUID := uuid.NewV4().String()
			replacementID := "replacement-fixture"
			if sameProvider {
				replacementID = "preparation-fixture"
			}
			_, err := database.SQLDB().ExecContext(t.Context(), `INSERT INTO environment_sandboxes (
    uuid, external_id, organization_uuid, workspace_uuid, environment_uuid, environment_external_id,
    work_uuid, work_external_id, provider, template, provider_sandbox_id, state, metadata, created_at, updated_at)
    SELECT $1, $2, organization_uuid, workspace_uuid, environment_uuid, environment_external_id,
    work_uuid, work_external_id, provider, template, $3, 'creating', metadata, created_at + interval '1 second', NOW()
    FROM environment_sandboxes WHERE uuid=$4`, replacementUUID, "envsbx_"+replacementUUID, replacementID, record.UUID)
			if err != nil {
				t.Fatal(err)
			}
			var oldState string
			if err := database.SQLDB().QueryRowContext(t.Context(), `SELECT state FROM environment_sandboxes WHERE uuid=$1`, record.UUID).Scan(&oldState); err != nil {
				t.Fatal(err)
			}
			if oldState != "creating" {
				t.Fatalf("fixture hid creating orphan: %s", oldState)
			}
			provider := &preparationTestProvider{}
			runner := &Runner{db: database, provider: provider, logger: logging.LoggerOrDefault(nil)}
			runner.failCreatedSandbox(t.Context(), record, &work, "preparation-fixture", db.ErrInvalidState)
			var lastError *string
			var stoppedAt *time.Time
			if err := database.SQLDB().QueryRowContext(t.Context(), `SELECT state,last_error,stopped_at FROM environment_sandboxes WHERE uuid=$1`, record.UUID).Scan(&oldState, &lastError, &stoppedAt); err != nil {
				t.Fatal(err)
			}
			if oldState != "failed" || lastError == nil || stoppedAt == nil {
				t.Fatalf("replaced creating attempt not retired: state=%s error=%v stopped=%v", oldState, lastError, stoppedAt)
			}
			current, err := database.GetEnvironmentWork(t.Context(), work.WorkspaceUUID, work.EnvironmentExternalID, work.ExternalID)
			if err != nil || current.State != "active" {
				t.Fatalf("old cleanup changed replacement work: %s %v", current.State, err)
			}
			pending, found, err := database.GetPendingEnvironmentSandboxForWork(t.Context(), work)
			if err != nil || !found || pending.UUID != replacementUUID || pending.State != "creating" || pending.ProviderSandboxID == nil || *pending.ProviderSandboxID != replacementID {
				t.Fatalf("old cleanup changed replacement: %+v %v", pending, err)
			}
			if sameProvider {
				if len(provider.kills) != 0 {
					t.Fatalf("killed replacement's shared provider: %v", provider.kills)
				}
			} else if !slices.Equal(provider.kills, []string{"preparation-fixture"}) {
				t.Fatalf("wrong provider killed: %v", provider.kills)
			}
		})
	}
}

func TestSandboxPreparationExpiredAttemptIsRetired(t *testing.T) {
	database := preparationTestDatabase(t)
	work := preparationTestWork(t, database)
	scope := "organization"
	if _, err := database.CreateEnvironment(t.Context(), db.Environment{UUID: work.EnvironmentUUID, ExternalID: work.EnvironmentExternalID, OrganizationUUID: work.OrganizationUUID, WorkspaceUUID: work.WorkspaceUUID, CreatedByAPIKeyUUID: uuid.NewV4().String(), Name: "preparation", Config: []byte(`{}`), Metadata: []byte(`{}`), Scope: &scope, Provider: "e2b", ResolvedTemplate: "fixture", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	record := preparationTestSandbox(t, database, work)
	if _, err := database.SQLDB().ExecContext(t.Context(), `UPDATE environment_sandboxes SET created_at=$1 WHERE uuid=$2`, time.Now().Add(-sandboxPreparationMaxAge-time.Second), record.UUID); err != nil {
		t.Fatal(err)
	}
	provider := &preparationTestProvider{ttl: time.Minute, expires: time.Now().Add(time.Minute)}
	runner := &Runner{db: database, provider: provider, logger: logging.LoggerOrDefault(nil)}
	_, _, err := runner.EnsureSessionSandbox(t.Context(), db.CodeSession{ExternalID: "cse_preparation", OrganizationUUID: work.OrganizationUUID, WorkspaceUUID: work.WorkspaceUUID, EnvironmentExternalID: work.EnvironmentExternalID, SessionUUID: work.SessionUUID})
	if !errors.Is(err, db.ErrInvalidState) {
		t.Fatalf("expired attempt: %v", err)
	}
	var state string
	if err := database.SQLDB().QueryRowContext(t.Context(), `SELECT state FROM environment_sandboxes WHERE uuid=$1`, record.UUID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "failed" || provider.renewals != 0 {
		t.Fatalf("expired creating attempt kept alive: state=%s renewals=%d", state, provider.renewals)
	}
}

func TestEnsureSessionSandboxDoesNotRenewCreatedSandbox(t *testing.T) {
	database := preparationTestDatabase(t)
	work := preparationTestWork(t, database)
	scope := "organization"
	if _, err := database.CreateEnvironment(t.Context(), db.Environment{UUID: work.EnvironmentUUID, ExternalID: work.EnvironmentExternalID, OrganizationUUID: work.OrganizationUUID, WorkspaceUUID: work.WorkspaceUUID, CreatedByAPIKeyUUID: uuid.NewV4().String(), Name: "preparation", Config: []byte(`{}`), Metadata: []byte(`{}`), Scope: &scope, Provider: "e2b", ResolvedTemplate: "fixture", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	provider := &preparationTestProvider{ttl: time.Minute}
	cfg := config.Config{}
	cfg.E2B.SandboxTimeout = provider.ttl
	runner := &Runner{db: database, provider: provider, cfg: cfg, logger: logging.LoggerOrDefault(nil)}
	sandbox, timeoutAt, err := runner.EnsureSessionSandbox(t.Context(), db.CodeSession{ExternalID: "cse_preparation", OrganizationUUID: work.OrganizationUUID, WorkspaceUUID: work.WorkspaceUUID, EnvironmentExternalID: work.EnvironmentExternalID, SessionUUID: work.SessionUUID})
	if err != nil {
		t.Fatal(err)
	}
	stored, err := database.GetEnvironmentSandboxByUUID(t.Context(), work.OrganizationUUID, work.WorkspaceUUID, sandbox.UUID)
	if err != nil {
		t.Fatal(err)
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if provider.renewals != 0 || sandbox.State != "running" || timeoutAt.Before(sandbox.CreatedAt) || sandbox.LeaseExpiresAt == nil || !timeoutAt.Add(provider.ttl).Equal(*sandbox.LeaseExpiresAt) {
		t.Fatalf("created sandbox renewals=%d timeoutAt=%s createdAt=%s state=%s lease=%v", provider.renewals, timeoutAt, sandbox.CreatedAt, sandbox.State, sandbox.LeaseExpiresAt)
	}
	if stored.LeaseExpiresAt == nil || stored.LeaseExpiresAt.Sub(*sandbox.LeaseExpiresAt).Abs() >= time.Microsecond {
		t.Fatalf("stored lease=%v returned lease=%v", stored.LeaseExpiresAt, sandbox.LeaseExpiresAt)
	}
}

func TestSandboxPreparationInitialCheckRenewsOnlyAfterRenewalWindow(t *testing.T) {
	for _, tc := range []struct {
		name     string
		age      time.Duration
		renewals int
	}{
		{name: "fresh", renewals: 0},
		{name: "stale", age: 30 * time.Second, renewals: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database := preparationTestDatabase(t)
			work := preparationTestWork(t, database)
			provider := &preparationTestProvider{ttl: time.Minute, expires: time.Now().Add(time.Minute)}
			cfg := config.Config{}
			cfg.E2B.SandboxTimeout = provider.ttl
			runner := &Runner{db: database, provider: provider, cfg: cfg, logger: logging.LoggerOrDefault(nil)}
			record := preparationTestSandbox(t, database, work)
			record.CreatedAt = time.Now().Add(-tc.age)
			_, stop, _, err := runner.startSandboxPreparation(t.Context(), record, work, "preparation-fixture", false, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			stop()
			provider.mu.Lock()
			defer provider.mu.Unlock()
			if provider.renewals != tc.renewals {
				t.Fatalf("initial renewals = %d, want %d", provider.renewals, tc.renewals)
			}
		})
	}
}

func TestPooledSandboxPreparationChecksArchivedOwnerImmediately(t *testing.T) {
	database := preparationTestDatabase(t)
	work := preparationTestWork(t, database)
	provider := &preparationTestProvider{ttl: time.Minute, expires: time.Now().Add(time.Minute)}
	cfg := config.Config{}
	cfg.E2B.SandboxTimeout = provider.ttl
	runner := &Runner{db: database, provider: provider, cfg: cfg, logger: logging.LoggerOrDefault(nil)}
	record := preparationTestSandbox(t, database, work)
	poolEntryID := uuid.NewV4().String()
	record.PoolEntryUUID = &poolEntryID
	if _, err := database.SQLDB().ExecContext(t.Context(), `UPDATE sessions SET archived_at = NOW() WHERE uuid = $1`, work.SessionUUID); err != nil {
		t.Fatal(err)
	}
	_, stop, _, err := runner.startSandboxPreparation(t.Context(), record, work, "preparation-fixture", true, time.Now())
	if stop != nil {
		stop()
	}
	if !errors.Is(err, db.ErrInvalidState) {
		t.Fatalf("pooled startSandboxPreparation for archived session error = %v, want ErrInvalidState", err)
	}
	provider.mu.Lock()
	defer provider.mu.Unlock()
	if provider.renewals != 0 {
		t.Fatalf("pooled archived preparation renewed provider %d times, want 0", provider.renewals)
	}
}

func TestCancelledPoolWaiterTrimsExcessIdleAfterFailurePostgres(t *testing.T) {
	database := preparationTestDatabase(t)
	workA := preparationTestWork(t, database)
	env := db.Environment{
		UUID:             workA.EnvironmentUUID,
		ExternalID:       workA.EnvironmentExternalID,
		OrganizationUUID: workA.OrganizationUUID,
		WorkspaceUUID:    workA.WorkspaceUUID,
		Config:           []byte(`{"type":"cloud"}`),
	}
	res := e2bruntime.Resolution{Template: "fixture", Timeout: time.Minute, AllowInternetAccess: true}
	poolKey := sandboxPoolKeyFor(workA, env, res)
	provider := &preparationTestProvider{ttl: time.Minute, expires: time.Now().Add(time.Minute)}
	cfg := config.Config{}
	cfg.E2B.SandboxTimeout = time.Minute
	cfg.EnvironmentRunner.AgentMode = "brain"
	cfg.SandboxLifecycle.Enabled = true
	cfg.SandboxLifecycle.IdlePauseEnabled = true
	cfg.SandboxLifecycle.PoolEnabled = true
	cfg.SandboxLifecycle.PoolMaxIdlePerEnv = 1
	runner := &Runner{db: database, provider: provider, cfg: cfg, logger: logging.LoggerOrDefault(nil)}

	waiterRecord := createPreparationRecord(t, database, workA, nil)
	_, leave := runner.pool.join(poolKey)
	for _, provID := range []string{"prov-trim-1", "prov-trim-2"} {
		sbx := createPreparationRecord(t, database, workA, nil)
		if ok, _, err := database.TryReservePoolCreate(t.Context(), poolKey, sbx.UUID, 5, 2); err != nil || !ok {
			t.Fatalf("reserve %s: %t %v", provID, ok, err)
		}
		if _, err := database.RegisterLeasedPoolSandbox(t.Context(), poolKey, provID, sbx.UUID); err != nil {
			t.Fatal(err)
		}
		if err := database.MarkEnvironmentSandboxRunningWithPhase(t.Context(), sbx.WorkspaceUUID, sbx.ExternalID, provID, db.SandboxPhaseIdleRunning, time.Now().UTC().Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		sbx, err := database.GetEnvironmentSandboxByUUID(t.Context(), sbx.OrganizationUUID, sbx.WorkspaceUUID, sbx.UUID)
		if err != nil {
			t.Fatal(err)
		}
		if released, err := runner.ReleaseSandboxToPool(t.Context(), sbx); err != nil || !released {
			t.Fatalf("ReleaseSandboxToPool(%s) = (%t, %v)", provID, released, err)
		}
	}
	var idleBefore int
	if err := database.SQLDB().QueryRowContext(t.Context(), `SELECT count(*) FROM environment_sandbox_pool WHERE state='idle_paused'`).Scan(&idleBefore); err != nil || idleBefore != 2 {
		t.Fatalf("idleBefore = %d err=%v, want 2 while waiter active", idleBefore, err)
	}

	leave()
	runner.failCreatedSandbox(t.Context(), waiterRecord, &workA, "", context.Canceled)
	runner.trimExcessIdleForKey(t.Context(), poolKey)

	var idleAfter int
	if err := database.SQLDB().QueryRowContext(t.Context(), `SELECT count(*) FROM environment_sandbox_pool WHERE state='idle_paused'`).Scan(&idleAfter); err != nil || idleAfter != 1 {
		t.Fatalf("idleAfter = %d err=%v, want 1 after cancelled waiter retired", idleAfter, err)
	}
	provider.mu.Lock()
	kills := slices.Clone(provider.kills)
	provider.mu.Unlock()
	if len(kills) != 1 {
		t.Fatalf("kills after waiter cancel trim = %v, want 1 excess idle killed", kills)
	}
}

func insertActiveCodeSessionForWork(t *testing.T, database *db.DB, work db.EnvironmentWork) {
	t.Helper()
	if _, err := database.SQLDB().ExecContext(t.Context(),
		`INSERT INTO code_sessions (uuid, external_id, organization_uuid, workspace_uuid, environment_uuid, environment_external_id, session_uuid, session_external_id, status, worker_status)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, 'sesn_preparation', 'active', 'running')`,
		uuid.NewV4().String(), "cse_"+uuid.NewV4().String(), work.OrganizationUUID, work.WorkspaceUUID, work.EnvironmentUUID, work.EnvironmentExternalID, work.SessionUUID,
	); err != nil {
		t.Fatal(err)
	}
}

func TestFailCreatedSandboxKeepsStoppingWhenKillFailsAndRequeuesRecovery(t *testing.T) {
	for _, tc := range []struct {
		name           string
		killErr        error
		wantState      string
		wantStopReason string
	}{
		{name: "kill_fails", killErr: errors.New("provider unavailable"), wantState: "stopping", wantStopReason: "creation_failed"},
		{name: "kill_succeeds", killErr: nil, wantState: "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database := preparationTestDatabase(t)
			work := preparationTestWork(t, database)
			insertActiveCodeSessionForWork(t, database, work)
			record := preparationTestSandbox(t, database, work)
			provider := &preparationTestProvider{killErr: tc.killErr}
			runner := &Runner{db: database, provider: provider, logger: logging.LoggerOrDefault(nil)}

			runner.failCreatedSandbox(t.Context(), record, &work, "prov-recovery-1", errors.New("bootstrap failed"))

			var state string
			var stopReason sql.NullString
			if err := database.SQLDB().QueryRowContext(t.Context(), `SELECT state, stop_reason FROM environment_sandboxes WHERE uuid=$1`, record.UUID).Scan(&state, &stopReason); err != nil {
				t.Fatal(err)
			}
			if state != tc.wantState {
				t.Fatalf("sandbox state = %q, want %q", state, tc.wantState)
			}
			if tc.wantStopReason != "" && stopReason.String != tc.wantStopReason {
				t.Fatalf("sandbox stop_reason = %q, want %q", stopReason.String, tc.wantStopReason)
			}
			updatedWork, err := database.GetEnvironmentWork(t.Context(), work.WorkspaceUUID, work.EnvironmentExternalID, work.ExternalID)
			if err != nil || updatedWork.State != "queued" {
				t.Fatalf("work state = %q err=%v, want queued", updatedWork.State, err)
			}
			provider.mu.Lock()
			kills := slices.Clone(provider.kills)
			provider.mu.Unlock()
			if !slices.Equal(kills, []string{"prov-recovery-1"}) {
				t.Fatalf("kills = %v, want [prov-recovery-1]", kills)
			}
		})
	}
}

func TestFailedKillKeepsRecoveryWorkQueuedUntilCleanupThenClaimsFresh(t *testing.T) {
	database := preparationTestDatabase(t)
	work := preparationTestWork(t, database)
	scope := "organization"
	if _, err := database.CreateEnvironment(t.Context(), db.Environment{
		UUID: work.EnvironmentUUID, ExternalID: work.EnvironmentExternalID,
		OrganizationUUID: work.OrganizationUUID, WorkspaceUUID: work.WorkspaceUUID,
		CreatedByAPIKeyUUID: uuid.NewV4().String(), Name: "preparation",
		Config: []byte(`{"type":"cloud"}`), Metadata: []byte(`{}`),
		Scope: &scope, Provider: "e2b", ResolvedTemplate: "fixture", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	insertActiveCodeSessionForWork(t, database, work)
	record := preparationTestSandbox(t, database, work)
	provider := &preparationTestProvider{killErr: errors.New("provider unavailable")}
	runner := &Runner{db: database, provider: provider, logger: logging.LoggerOrDefault(nil)}

	runner.failCreatedSandbox(t.Context(), record, &work, "prov-recovery-wait", errors.New("bootstrap failed"))

	if _, err := database.SQLDB().ExecContext(t.Context(), `UPDATE environment_work SET claim_expires_at = NOW() - interval '1 second' WHERE uuid = $1`, work.UUID); err != nil {
		t.Fatal(err)
	}
	claimedBeforeCleanup, err := database.PollNextEnvironmentWork(t.Context(), "runner-pass-2", 5*time.Second)
	if err != nil {
		t.Fatalf("PollNextEnvironmentWork before cleanup error = %v", err)
	}
	if claimedBeforeCleanup != nil {
		t.Fatalf("work claimed while failed sandbox still stopping: %+v", claimedBeforeCleanup)
	}
	midWork, err := database.GetEnvironmentWork(t.Context(), work.WorkspaceUUID, work.EnvironmentExternalID, work.ExternalID)
	if err != nil || midWork.State != "queued" {
		t.Fatalf("work state before cleanup = %q err=%v, want queued", midWork.State, err)
	}

	completed, err := database.CompleteSandboxReclamation(t.Context(), db.SandboxReclaimTarget{
		OrganizationUUID:  record.OrganizationUUID,
		WorkspaceUUID:     record.WorkspaceUUID,
		SandboxUUID:       record.UUID,
		ProviderSandboxID: "prov-recovery-wait",
		Reclaiming:        true,
	})
	if err != nil || !completed {
		t.Fatalf("CompleteSandboxReclamation() = (%t, %v), want (true, nil)", completed, err)
	}

	claimedAfterCleanup, err := database.PollNextEnvironmentWork(t.Context(), "runner-pass-3", 5*time.Second)
	if err != nil || claimedAfterCleanup == nil || claimedAfterCleanup.UUID != work.UUID {
		t.Fatalf("PollNextEnvironmentWork after cleanup = (%+v, %v), want work %s", claimedAfterCleanup, err, work.UUID)
	}
}

func TestFailCreatedSandboxSlowKillSavesWorkOutcomeAfterOuterCleanupExpiry(t *testing.T) {
	origCleanup, origKill, origFinish := sandboxCleanupTimeout, sandboxKillTimeout, sandboxFinishCleanupTimeout
	sandboxCleanupTimeout = 30 * time.Millisecond
	sandboxKillTimeout = 90 * time.Millisecond
	sandboxFinishCleanupTimeout = 2 * time.Second
	t.Cleanup(func() {
		sandboxCleanupTimeout = origCleanup
		sandboxKillTimeout = origKill
		sandboxFinishCleanupTimeout = origFinish
	})

	for _, tc := range []struct {
		name      string
		killDelay time.Duration
		wantState string
	}{
		{name: "slow_kill_succeeds_after_outer_expiry", killDelay: 55 * time.Millisecond, wantState: "failed"},
		{name: "slow_kill_times_out_after_outer_expiry", killDelay: 250 * time.Millisecond, wantState: "stopping"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database := preparationTestDatabase(t)
			work := preparationTestWork(t, database)
			insertActiveCodeSessionForWork(t, database, work)
			record := preparationTestSandbox(t, database, work)
			provider := &preparationTestProvider{
				onKill: func(ctx context.Context, _ string) error {
					timer := time.NewTimer(tc.killDelay)
					defer timer.Stop()
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-timer.C:
						return nil
					}
				},
			}
			runner := &Runner{db: database, provider: provider, logger: logging.LoggerOrDefault(nil)}

			runner.failCreatedSandbox(t.Context(), record, &work, "prov-slow-kill", errors.New("bootstrap failed"))

			var state string
			if err := database.SQLDB().QueryRowContext(t.Context(), `SELECT state FROM environment_sandboxes WHERE uuid=$1`, record.UUID).Scan(&state); err != nil {
				t.Fatal(err)
			}
			if state != tc.wantState {
				t.Fatalf("sandbox state = %q, want %q", state, tc.wantState)
			}
			updatedWork, err := database.GetEnvironmentWork(t.Context(), work.WorkspaceUUID, work.EnvironmentExternalID, work.ExternalID)
			if err != nil || updatedWork.State != "queued" {
				t.Fatalf("work state = %q err=%v, want queued", updatedWork.State, err)
			}
		})
	}
}

func TestReleaseSandboxToPoolSkipsExcessIdleEvictionWhenWaitersExist(t *testing.T) {
	for _, withWaiter := range []bool{true, false} {
		t.Run(fmt.Sprintf("with_waiter_%t", withWaiter), func(t *testing.T) {
			database := preparationTestDatabase(t)
			work := preparationTestWork(t, database)
			record := createPreparationRecord(t, database, work, nil)
			poolKey := db.SandboxPoolKey{
				OrganizationUUID:  work.OrganizationUUID,
				WorkspaceUUID:     work.WorkspaceUUID,
				EnvironmentUUID:   work.EnvironmentUUID,
				Template:          "fixture",
				NetworkPolicyHash: "net-release-test",
			}
			if ok, _, err := database.TryReservePoolCreate(t.Context(), poolKey, record.UUID, 5, 2); err != nil || !ok {
				t.Fatalf("reserve: %t %v", ok, err)
			}
			entry, err := database.RegisterLeasedPoolSandbox(t.Context(), poolKey, "prov-release-1", record.UUID)
			if err != nil {
				t.Fatal(err)
			}
			leaseExp := time.Now().UTC().Add(time.Minute)
			if err := database.MarkEnvironmentSandboxRunningWithPhase(t.Context(), record.WorkspaceUUID, record.ExternalID, "prov-release-1", db.SandboxPhaseIdleRunning, leaseExp); err != nil {
				t.Fatal(err)
			}
			record, err = database.GetEnvironmentSandboxByUUID(t.Context(), record.OrganizationUUID, record.WorkspaceUUID, record.UUID)
			if err != nil {
				t.Fatal(err)
			}

			provider := &preparationTestProvider{ttl: time.Minute, expires: leaseExp}
			cfg := config.Config{}
			cfg.E2B.SandboxTimeout = time.Minute
			cfg.SandboxLifecycle.PoolMaxIdlePerEnv = 0
			runner := &Runner{db: database, provider: provider, cfg: cfg, logger: logging.LoggerOrDefault(nil)}

			var waiter *poolKeyLimit
			if withWaiter {
				var leave func()
				waiter, leave = runner.pool.join(poolKey)
				defer leave()
			}

			released, err := runner.ReleaseSandboxToPool(t.Context(), record)
			if err != nil || !released {
				t.Fatalf("ReleaseSandboxToPool() = (%v, %v), want (true, nil)", released, err)
			}
			gotEntry, found, err := database.GetSandboxPoolEntryByUUID(t.Context(), entry.OrganizationUUID, entry.WorkspaceUUID, entry.UUID)
			if err != nil || !found {
				t.Fatalf("GetSandboxPoolEntryByUUID() = (%v, %v)", found, err)
			}
			provider.mu.Lock()
			kills := slices.Clone(provider.kills)
			provider.mu.Unlock()

			if withWaiter {
				select {
				case <-waiter.wake:
				default:
					t.Fatal("expected waiter to wake on release")
				}
				if gotEntry.State != "idle_paused" || len(kills) != 0 {
					t.Fatalf("with waiter: state=%q kills=%v, want idle_paused and no kills", gotEntry.State, kills)
				}
			} else {
				if gotEntry.State != "destroyed" || !slices.Equal(kills, []string{"prov-release-1"}) {
					t.Fatalf("without waiter: state=%q kills=%v, want destroyed and [prov-release-1]", gotEntry.State, kills)
				}
			}
		})
	}
}

func TestStopWorkForceAfterNonForceStillKillsDrainingPoolSandbox(t *testing.T) {
	database := preparationTestDatabase(t)
	work := preparationTestWork(t, database)
	env := db.Environment{
		UUID:             work.EnvironmentUUID,
		ExternalID:       work.EnvironmentExternalID,
		OrganizationUUID: work.OrganizationUUID,
		WorkspaceUUID:    work.WorkspaceUUID,
		Config:           []byte(`{"type":"cloud"}`),
	}
	record := createPreparationRecord(t, database, work, nil)
	poolKey := db.SandboxPoolKey{
		OrganizationUUID:  work.OrganizationUUID,
		WorkspaceUUID:     work.WorkspaceUUID,
		EnvironmentUUID:   work.EnvironmentUUID,
		Template:          "fixture",
		NetworkPolicyHash: "net-stop-test",
	}
	if ok, _, err := database.TryReservePoolCreate(t.Context(), poolKey, record.UUID, 5, 2); err != nil || !ok {
		t.Fatalf("reserve: %t %v", ok, err)
	}
	entry, err := database.RegisterLeasedPoolSandbox(t.Context(), poolKey, "prov-stop-1", record.UUID)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.MarkEnvironmentSandboxRunningWithPhase(t.Context(), record.WorkspaceUUID, record.ExternalID, "prov-stop-1", db.SandboxPhaseIdleRunning, time.Now().UTC().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}

	var killCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete && r.URL.Path == "/sandboxes/prov-stop-1" {
			killCalls.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	cfg := config.Config{}
	cfg.E2B.APIKey = "e2b_0000000000000000000000000000000000000000"
	cfg.E2B.APIURL = server.URL
	cfg.E2B.SandboxURL = server.URL
	cfg.E2B.RequestTimeout = time.Second
	handler := NewHandler(cfg, database, logging.LoggerOrDefault(nil))

	handler.markSandboxStoppingForWork(t.Context(), env, work)
	midEntry, found, err := database.GetSandboxPoolEntryByUUID(t.Context(), entry.OrganizationUUID, entry.WorkspaceUUID, entry.UUID)
	if err != nil || !found || midEntry.State != "draining" {
		t.Fatalf("after non-force stop: entry=(%v, %q, %v), want draining", found, midEntry.State, err)
	}

	if err := handler.killSandboxForWork(t.Context(), env, work); err != nil {
		t.Fatalf("force killSandboxForWork() error = %v", err)
	}
	if got := killCalls.Load(); got != 1 {
		t.Fatalf("provider kill calls = %d, want 1", got)
	}
	finalEntry, found, err := database.GetSandboxPoolEntryByUUID(t.Context(), entry.OrganizationUUID, entry.WorkspaceUUID, entry.UUID)
	if err != nil || !found || finalEntry.State != "destroyed" {
		t.Fatalf("after force stop: entry=(%v, %q, %v), want destroyed", found, finalEntry.State, err)
	}
	finalSandbox, err := database.GetEnvironmentSandboxByUUID(t.Context(), record.OrganizationUUID, record.WorkspaceUUID, record.UUID)
	if err != nil || finalSandbox.State != "stopped" {
		t.Fatalf("after force stop: sandbox=(%q, %v), want stopped", finalSandbox.State, err)
	}

	reusedRecord := createPreparationRecord(t, database, work, nil)
	if ok, _, err := database.TryReservePoolCreate(t.Context(), poolKey, reusedRecord.UUID, 5, 2); err != nil || !ok {
		t.Fatalf("reserve: %t %v", ok, err)
	}
	reusedEntry, err := database.RegisterLeasedPoolSandbox(t.Context(), poolKey, "prov-released-2", reusedRecord.UUID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.SQLDB().ExecContext(t.Context(), `UPDATE environment_sandbox_pool SET state='idle_paused', leased_sandbox_uuid=NULL WHERE uuid=$1`, reusedEntry.UUID); err != nil {
		t.Fatal(err)
	}
	reusedRecord.PoolEntryUUID = &reusedEntry.UUID
	spy := &preparationTestProvider{}
	killed, err := drainAndKillProviderSandbox(t.Context(), database, spy, reusedRecord, "prov-released-2")
	if err != nil || killed || len(spy.kills) != 0 {
		t.Fatalf("idle_paused pool entry must skip kill: killed=%v err=%v kills=%v", killed, err, spy.kills)
	}
}

func TestProvisionPoolSandboxKillsProviderOnRegisterFailure(t *testing.T) {
	database := preparationTestDatabase(t)
	work := preparationTestWork(t, database)
	record := createPreparationRecord(t, database, work, nil)
	provider := &preparationTestProvider{ttl: time.Minute, onCreate: func() {
		now := time.Now().UTC()
		if err := database.UpdateEnvironmentSandboxState(t.Context(), record.WorkspaceUUID, record.ExternalID, "stopped", nil, nil, &now); err != nil {
			t.Fatal(err)
		}
	}}
	cfg := config.Config{}
	cfg.E2B.SandboxTimeout = time.Minute
	cfg.SandboxLifecycle.PoolEnabled = true
	cfg.EnvironmentRunner.AgentMode = "brain"
	runner := &Runner{db: database, provider: provider, cfg: cfg, logger: logging.LoggerOrDefault(nil)}

	env := db.Environment{UUID: work.EnvironmentUUID, ExternalID: work.EnvironmentExternalID, Config: []byte(`{"type":"cloud"}`)}
	res := e2bruntime.Resolution{Template: "fixture", Timeout: time.Minute, AllowInternetAccess: true}
	_, err := runner.provisionOrAcquireProviderSandbox(t.Context(), &record, env, &work, res, true)
	if !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("provisionOrAcquireProviderSandbox() error = %v, want sql.ErrNoRows", err)
	}
	provider.mu.Lock()
	kills := slices.Clone(provider.kills)
	provider.mu.Unlock()
	if !slices.Equal(kills, []string{"preparation-fixture"}) {
		t.Fatalf("expected immediate kill of unregistered provider sandbox, kills=%v", kills)
	}
	var count int
	if err := database.SQLDB().QueryRowContext(t.Context(), `SELECT count(*) FROM environment_sandbox_pool`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("pool rows = %d, want 0 after rolled-back register", count)
	}
}
