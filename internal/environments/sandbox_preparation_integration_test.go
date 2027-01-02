//go:build integration

package environments

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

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
	p.expires = time.Now().Add(p.ttl)
	if p.onCreate != nil {
		p.onCreate()
	}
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
			_, stop, _, _, err := runner.startSandboxPreparation(t.Context(), record, work, "preparation-fixture", time.Now())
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

func TestSandboxPreparationForceStopClaimBeatsFailureCleanup(t *testing.T) {
	database := preparationTestDatabase(t)
	work := preparationTestWork(t, database)
	record := preparationTestSandbox(t, database, work)
	if _, err := database.SQLDB().ExecContext(t.Context(), `INSERT INTO code_sessions(external_id,organization_uuid,workspace_uuid,session_uuid,session_external_id,environment_uuid,environment_external_id,metadata,current_worker_epoch) SELECT 'cse_force_stop',organization_uuid,workspace_uuid,uuid,external_id,environment_uuid,environment_external_id,'{"config":{"worker_transport":"claim"}}',1 FROM sessions WHERE uuid=$1`, work.SessionUUID); err != nil {
		t.Fatal(err)
	}
	provider := &preparationTestProvider{}
	runner := &Runner{db: database, provider: provider, logger: logging.LoggerOrDefault(nil)}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	tx, err := database.SQLDB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT 1 FROM environment_sandboxes WHERE uuid=$1 FOR UPDATE`, record.UUID); err != nil {
		t.Fatal(err)
	}
	waitLocked := func(n int) {
		t.Helper()
		for {
			var count int
			if err := database.SQLDB().QueryRowContext(ctx, `SELECT count(*) FROM pg_stat_activity WHERE wait_event_type='Lock' AND query ILIKE '%environment_sandboxes%'`).Scan(&count); err != nil {
				t.Fatal(err)
			}
			if count >= n {
				return
			}
			time.Sleep(time.Millisecond)
		}
	}
	claimErr := make(chan error, 1)
	go func() {
		claim, err := database.ClaimEnvironmentSandboxStopping(ctx, record.WorkspaceUUID, record.ExternalID, *record.ProviderSandboxID)
		if err == nil && claim != db.EnvironmentSandboxForceStopClaimed {
			err = errors.New(string(claim))
		}
		claimErr <- err
	}()
	waitLocked(1)
	done := make(chan bool, 1)
	go func() {
		done <- runner.failCreatedSandbox(ctx, record, &work, *record.ProviderSandboxID, errors.New("mount failed"))
	}()
	waitLocked(2)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-claimErr; err != nil {
		t.Fatal(err)
	}
	<-done
	updated, err := database.RecordEnvironmentSandboxStoppingError(ctx, record.WorkspaceUUID, record.ExternalID, *record.ProviderSandboxID, "kill timed out")
	if err != nil {
		t.Fatal(err)
	}
	state, _, err := database.GetEnvironmentSandboxStopStatus(ctx, record.WorkspaceUUID, record.ExternalID)
	if err != nil {
		t.Fatal(err)
	}
	currentWork, err := database.GetEnvironmentWork(ctx, work.WorkspaceUUID, work.EnvironmentExternalID, work.ExternalID)
	if err != nil {
		t.Fatal(err)
	}
	if state != "stopping" || currentWork.State != "active" || !updated || len(provider.kills) != 0 {
		t.Fatalf("sandbox=%s work=%s RecordStoppingError=%v kills=%v", state, currentWork.State, updated, provider.kills)
	}
}

func TestSandboxPreparationOwnerLockTimeoutRetriesAndCleansUp(t *testing.T) {
	database := preparationTestDatabase(t)
	work := preparationTestWork(t, database)
	record := preparationTestSandbox(t, database, work)
	ctx := t.Context()
	if _, err := database.SQLDB().ExecContext(ctx, `INSERT INTO code_sessions(external_id,organization_uuid,workspace_uuid,session_uuid,session_external_id,environment_uuid,environment_external_id,metadata,current_worker_epoch) SELECT 'cse_owner_wait',organization_uuid,workspace_uuid,uuid,external_id,environment_uuid,environment_external_id,'{"config":{"worker_transport":"claim"}}',1 FROM sessions WHERE uuid=$1`, work.SessionUUID); err != nil {
		t.Fatal(err)
	}
	scope := "organization"
	if _, err := database.CreateEnvironment(ctx, db.Environment{UUID: work.EnvironmentUUID, ExternalID: work.EnvironmentExternalID, OrganizationUUID: work.OrganizationUUID, WorkspaceUUID: work.WorkspaceUUID, CreatedByAPIKeyUUID: uuid.NewV4().String(), Name: "owner-wait", Config: []byte(`{"type":"cloud","networking":{"type":"unrestricted"}}`), Metadata: []byte(`{}`), Scope: &scope, Provider: "e2b", ResolvedTemplate: "fixture", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	provider := &preparationTestProvider{}
	runner := &Runner{db: database, provider: provider, logger: logging.LoggerOrDefault(nil), failCleanupBudget: 200 * time.Millisecond}
	runner.cfg.EnvironmentRunner.AgentMode = "brain"
	tx, err := database.SQLDB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT uuid FROM sessions WHERE uuid=$1 FOR UPDATE`, work.SessionUUID); err != nil {
		t.Fatal(err)
	}
	released := make(chan error, 1)
	time.AfterFunc(350*time.Millisecond, func() { released <- tx.Commit() })
	runner.failCreatedSandbox(ctx, record, &work, *record.ProviderSandboxID, errors.New("mount failed"))
	if err := <-released; err != nil {
		t.Fatal(err)
	}
	var state, workState string
	if err := database.SQLDB().QueryRowContext(ctx, `SELECT s.state,w.state FROM environment_sandboxes s JOIN environment_work w ON w.uuid=s.work_uuid WHERE s.uuid=$1`, record.UUID).Scan(&state, &workState); err != nil {
		t.Fatal(err)
	}
	if state != "failed" || workState != "queued" || !slices.Equal(provider.kills, []string{*record.ProviderSandboxID}) {
		t.Fatalf("sandbox=%s work=%s kills=%v, want failed/queued/[%s]", state, workState, provider.kills, *record.ProviderSandboxID)
	}
	nextCtx, cancel := context.WithTimeout(ctx, 350*time.Millisecond)
	defer cancel()
	_, _, err = runner.EnsureSessionSandbox(nextCtx, db.CodeSession{ExternalID: "cse_owner_wait", OrganizationUUID: work.OrganizationUUID, WorkspaceUUID: work.WorkspaceUUID, EnvironmentExternalID: work.EnvironmentExternalID, SessionUUID: work.SessionUUID})
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("follow-up EnsureSessionSandbox joined dead sandbox: %v", err)
	}
}

func TestSandboxPreparationUnboundCanceledCreateKillsOrphanOnLockTimeout(t *testing.T) {
	database := preparationTestDatabase(t)
	work := preparationTestWork(t, database)
	ctx := t.Context()
	record, err := database.CreateEnvironmentSandbox(ctx, db.EnvironmentSandbox{
		UUID: uuid.NewV4().String(), ExternalID: "envsbx_" + uuid.NewV4().String(),
		OrganizationUUID: work.OrganizationUUID, WorkspaceUUID: work.WorkspaceUUID,
		EnvironmentUUID: work.EnvironmentUUID, EnvironmentExternalID: work.EnvironmentExternalID,
		WorkUUID: &work.UUID, WorkExternalID: &work.ExternalID,
		Provider: "e2b", Template: "fixture", State: "creating", Metadata: []byte(`{}`), CreatedAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := database.SQLDB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT uuid FROM sessions WHERE uuid=$1 FOR UPDATE`, work.SessionUUID); err != nil {
		t.Fatal(err)
	}
	provider := &preparationTestProvider{}
	runner := &Runner{db: database, provider: provider, logger: logging.LoggerOrDefault(nil), failCleanupBudget: 80 * time.Millisecond}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	runner.failCreatedSandboxAttempt(canceledCtx, record, &work, "orphan-unbound-sbx", context.Canceled, sandboxBindConfirmedUnbound)
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	var state string
	var boundID *string
	if err := database.SQLDB().QueryRowContext(ctx, `SELECT state, provider_sandbox_id FROM environment_sandboxes WHERE uuid=$1`, record.UUID).Scan(&state, &boundID); err != nil {
		t.Fatal(err)
	}
	if state != "creating" || boundID != nil || !slices.Equal(provider.kills, []string{"orphan-unbound-sbx"}) {
		t.Fatalf("state=%q boundID=%v kills=%v, want creating/nil/[orphan-unbound-sbx]", state, boundID, provider.kills)
	}
}

func TestSandboxPreparationStoppedThenReplacedSkipsDuplicateKill(t *testing.T) {
	ctx := t.Context()
	database := preparationTestDatabase(t)
	work := preparationTestWork(t, database)
	old := preparationTestSandbox(t, database, work)
	provider := &preparationTestProvider{}
	handler := &Handler{db: database, sandboxKiller: provider}
	if err := handler.killSingleSandboxForForceStop(ctx, work.WorkspaceUUID, old); err != nil {
		t.Fatal(err)
	}
	next := old
	next.UUID = uuid.NewV4().String()
	next.ExternalID = "envsbx_" + next.UUID
	next.ProviderSandboxID = nil
	next.CreatedAt = time.Now().UTC()
	if got, err := database.CreateEnvironmentSandbox(ctx, next); err != nil || got.UUID != next.UUID {
		t.Fatalf("CreateEnvironmentSandbox() = (%s, %v)", got.UUID, err)
	}
	runner := &Runner{db: database, provider: provider, logger: logging.LoggerOrDefault(nil)}
	runner.failCreatedSandbox(ctx, old, &work, *old.ProviderSandboxID, db.ErrInvalidState)
	var oldState string
	if err := database.SQLDB().QueryRowContext(ctx, `SELECT state FROM environment_sandboxes WHERE uuid=$1`, old.UUID).Scan(&oldState); err != nil {
		t.Fatal(err)
	}
	pending, found, err := database.GetPendingEnvironmentSandboxForWork(ctx, work)
	if err != nil || !found || pending.UUID != next.UUID || pending.State != "creating" || oldState != "stopped" || !slices.Equal(provider.kills, []string{*old.ProviderSandboxID}) {
		t.Fatalf("old=%q pending=(%t,%s,%q) kills=%v err=%v", oldState, found, pending.UUID, pending.State, provider.kills, err)
	}
}

func TestSandboxPreparationCreateEnvironmentSandboxBindAndReplacementGuards(t *testing.T) {
	for _, tc := range []struct {
		name      string
		wantKills []string
		setup     func(t *testing.T, database *db.DB, work db.EnvironmentWork, cancel context.CancelFunc) func()
	}{
		{
			name:      "beforeBind",
			wantKills: []string{"preparation-fixture"},
			setup: func(t *testing.T, database *db.DB, work db.EnvironmentWork, cancel context.CancelFunc) func() {
				tx, err := database.SQLDB().BeginTx(t.Context(), nil)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := tx.ExecContext(t.Context(), `SELECT uuid FROM sessions WHERE uuid=$1 FOR UPDATE`, work.SessionUUID); err != nil {
					t.Fatal(err)
				}
				cancel()
				return func() { _ = tx.Rollback() }
			},
		},
		{
			name:      "duringLock",
			wantKills: []string{"preparation-fixture"},
			setup: func(t *testing.T, database *db.DB, work db.EnvironmentWork, cancel context.CancelFunc) func() {
				tx, err := database.SQLDB().BeginTx(t.Context(), nil)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := tx.ExecContext(t.Context(), `SELECT uuid FROM sessions WHERE uuid=$1 FOR UPDATE`, work.SessionUUID); err != nil {
					t.Fatal(err)
				}
				timer := time.AfterFunc(40*time.Millisecond, cancel)
				return func() { timer.Stop(); _ = tx.Rollback() }
			},
		},
		{
			name:      "dbError",
			wantKills: []string{"preparation-fixture"},
			setup: func(t *testing.T, database *db.DB, _ db.EnvironmentWork, _ context.CancelFunc) func() {
				_, err := database.SQLDB().ExecContext(t.Context(), `
CREATE FUNCTION reject_sandbox_update() RETURNS trigger AS $$
BEGIN
	RAISE EXCEPTION 'bind rejected';
END;
$$ LANGUAGE plpgsql;
CREATE TRIGGER trg_reject_sandbox_update BEFORE UPDATE ON environment_sandboxes FOR EACH ROW EXECUTE FUNCTION reject_sandbox_update();`)
				if err != nil {
					t.Fatal(err)
				}
				return func() {}
			},
		},
		{
			name: "sharedReplacement",
			setup: func(t *testing.T, database *db.DB, work db.EnvironmentWork, cancel context.CancelFunc) func() {
				replacementUUID := uuid.NewV4().String()
				_, err := database.SQLDB().ExecContext(t.Context(), `INSERT INTO environment_sandboxes (
	uuid, external_id, organization_uuid, workspace_uuid, environment_uuid, environment_external_id,
	work_uuid, work_external_id, provider, template, provider_sandbox_id, state, metadata, created_at, updated_at)
	VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'e2b', 'fixture', 'preparation-fixture', 'creating', '{}', NOW() + interval '1 second', NOW())`,
					replacementUUID, "envsbx_"+replacementUUID, work.OrganizationUUID, work.WorkspaceUUID,
					work.EnvironmentUUID, work.EnvironmentExternalID, work.UUID, work.ExternalID)
				if err != nil {
					t.Fatal(err)
				}
				cancel()
				return func() {}
			},
		},
		{
			name:      "distinctReplacement",
			wantKills: []string{"preparation-fixture"},
			setup: func(t *testing.T, database *db.DB, work db.EnvironmentWork, cancel context.CancelFunc) func() {
				replacementUUID := uuid.NewV4().String()
				_, err := database.SQLDB().ExecContext(t.Context(), `INSERT INTO environment_sandboxes (
	uuid, external_id, organization_uuid, workspace_uuid, environment_uuid, environment_external_id,
	work_uuid, work_external_id, provider, template, provider_sandbox_id, state, metadata, created_at, updated_at)
	VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'e2b', 'fixture', 'other-live-sandbox', 'creating', '{}', NOW() + interval '1 second', NOW())`,
					replacementUUID, "envsbx_"+replacementUUID, work.OrganizationUUID, work.WorkspaceUUID,
					work.EnvironmentUUID, work.EnvironmentExternalID, work.UUID, work.ExternalID)
				if err != nil {
					t.Fatal(err)
				}
				cancel()
				return func() {}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database := preparationTestDatabase(t)
			work := preparationTestWork(t, database)
			runCtx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var release func()
			provider := &preparationTestProvider{
				ttl: time.Minute,
				onCreate: func() {
					release = tc.setup(t, database, work, cancel)
				},
			}
			runner := &Runner{db: database, provider: provider, logger: logging.LoggerOrDefault(nil), failCleanupBudget: 80 * time.Millisecond}
			env := db.Environment{UUID: work.EnvironmentUUID, ExternalID: work.EnvironmentExternalID, Config: []byte(`{}`)}
			ctx, run := startRunnerRun(runCtx, work)
			_, err := runner.createEnvironmentSandbox(ctx, run, env, &work, nil)
			run.end(ctx, err)
			if release != nil {
				release()
			}
			if err == nil {
				t.Fatalf("%s: createEnvironmentSandbox() error = nil, want non-nil", tc.name)
			}
			provider.mu.Lock()
			kills := append([]string(nil), provider.kills...)
			provider.mu.Unlock()
			if !slices.Equal(kills, tc.wantKills) {
				t.Fatalf("%s: kills = %v, want %v", tc.name, kills, tc.wantKills)
			}
		})
	}
}

func TestSandboxPreparationSharedBindDuringRetireSkipsKill(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 20*time.Second)
	defer stop()
	database := preparationTestDatabase(t)
	work := preparationTestWork(t, database)
	parent, cancel := context.WithCancel(ctx)
	defer cancel()
	provider := &preparationTestProvider{ttl: time.Minute}
	runner := &Runner{db: database, provider: provider, logger: logging.LoggerOrDefault(nil), failCleanupBudget: 8 * time.Second}
	bindDone := make(chan error, 1)
	unlockDone := make(chan error, 1)
	var next db.EnvironmentSandbox
	waitBlocked := func(blocker int) (int, error) {
		barrier, end := context.WithTimeout(ctx, 5*time.Second)
		defer end()
		for {
			var pid int
			err := database.SQLDB().QueryRowContext(barrier, "SELECT coalesce(max(pid),0) FROM pg_stat_activity WHERE $1=ANY(pg_blocking_pids(pid))", blocker).Scan(&pid)
			if err != nil || pid != 0 {
				return pid, err
			}
			time.Sleep(time.Millisecond)
		}
	}
	provider.onCreate = func() {
		old, ok, err := database.GetPendingEnvironmentSandboxForWork(ctx, work)
		if err != nil || !ok || old.ProviderSandboxID != nil {
			t.Fatalf("old record: %v", err)
		}
		if err := database.UpdateEnvironmentSandboxState(ctx, work.WorkspaceUUID, old.ExternalID, "failed", nil, nil, nil); err != nil {
			t.Fatal(err)
		}
		next = old
		next.UUID = uuid.NewV4().String()
		next.ExternalID = "envsbx_" + next.UUID
		next.CreatedAt = time.Now().UTC()
		got, err := database.CreateEnvironmentSandbox(ctx, next)
		if err != nil || got.UUID != next.UUID || got.ProviderSandboxID != nil {
			t.Fatalf("replacement: %v", err)
		}
		tx, err := database.SQLDB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tx.Rollback() })
		var blocker int
		if err := tx.QueryRowContext(ctx, "SELECT pg_backend_pid() FROM environment_sandboxes WHERE uuid=$1 FOR UPDATE", next.UUID).Scan(&blocker); err != nil {
			t.Fatal(err)
		}
		go func() {
			_, err := database.BindEnvironmentSandboxProvider(ctx, work.WorkspaceUUID, next.ExternalID, "preparation-fixture")
			bindDone <- err
		}()
		binder, err := waitBlocked(blocker)
		if err != nil {
			t.Fatalf("bind not blocked: %v", err)
		}
		go func() {
			_, err := waitBlocked(binder)
			unlockDone <- errors.Join(err, tx.Commit())
		}()
		cancel()
	}
	runCtx, run := startRunnerRun(parent, work)
	_, err := runner.createEnvironmentSandbox(runCtx, run, db.Environment{UUID: work.EnvironmentUUID, ExternalID: work.EnvironmentExternalID, Config: []byte(`{}`)}, &work, nil)
	run.end(runCtx, err)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("create err = %v, want Canceled", err)
	}
	if err := <-unlockDone; err != nil {
		t.Fatalf("cleanup did not wait for binding: %v", err)
	}
	if err := <-bindDone; err != nil {
		t.Fatalf("binding err = %v", err)
	}
	live, found, err := database.GetPendingEnvironmentSandboxForWork(ctx, work)
	if err != nil || !found || live.UUID != next.UUID || live.ProviderSandboxID == nil || *live.ProviderSandboxID != "preparation-fixture" {
		t.Fatalf("live replacement = (%t, %+v, %v)", found, live, err)
	}
	provider.mu.Lock()
	kills := append([]string(nil), provider.kills...)
	provider.mu.Unlock()
	if len(kills) != 0 {
		t.Fatalf("kills = %v, want [] (shared replacement bound during retire wait)", kills)
	}
}

func TestSandboxPreparationSharedAfterLookupTimeout(t *testing.T) {
	for _, tc := range []struct {
		name               string
		replacementID      string
		releaseOnWaitDelta int64
		wantKills          []string
	}{
		{name: "shared_after_lookup_timeout", replacementID: "preparation-fixture", releaseOnWaitDelta: 2},
		{name: "shared_control_initial_lookup", replacementID: "preparation-fixture", releaseOnWaitDelta: 1},
		{name: "distinct_after_lookup_timeout", replacementID: "other-live-sandbox", releaseOnWaitDelta: 2, wantKills: []string{"preparation-fixture"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database := preparationTestDatabase(t)
			ctx := t.Context()
			work := preparationTestWork(t, database)
			parent, cancel := context.WithCancel(ctx)
			defer cancel()
			provider := &preparationTestProvider{ttl: time.Minute}
			runner := &Runner{db: database, provider: provider, logger: logging.LoggerOrDefault(nil), failCleanupBudget: 250 * time.Millisecond}
			var next db.EnvironmentSandbox
			released := make(chan error, 1)
			provider.onCreate = func() {
				old, ok, err := database.GetPendingEnvironmentSandboxForWork(ctx, work)
				if err != nil || !ok || old.ProviderSandboxID != nil {
					t.Fatalf("old: %v", err)
				}
				if err := database.UpdateEnvironmentSandboxState(ctx, work.WorkspaceUUID, old.ExternalID, "failed", nil, nil, nil); err != nil {
					t.Fatal(err)
				}
				next = old
				next.UUID = uuid.NewV4().String()
				next.ExternalID = "envsbx_" + next.UUID
				next.CreatedAt = time.Now().UTC()
				if got, err := database.CreateEnvironmentSandbox(ctx, next); err != nil || got.UUID != next.UUID {
					t.Fatalf("replacement: %v", err)
				}
				if _, err := database.BindEnvironmentSandboxProvider(ctx, work.WorkspaceUUID, next.ExternalID, tc.replacementID); err != nil {
					t.Fatal(err)
				}
				pool := database.SQLDB()
				pool.SetMaxOpenConns(1)
				held, err := pool.Conn(ctx)
				if err != nil {
					t.Fatal(err)
				}
				waits := pool.Stats().WaitCount
				go func() {
					until := time.Now().Add(3 * time.Second)
					for pool.Stats().WaitCount < waits+tc.releaseOnWaitDelta && time.Now().Before(until) {
						time.Sleep(time.Millisecond)
					}
					released <- held.Close()
				}()
				cancel()
			}
			runCtx, run := startRunnerRun(parent, work)
			_, err := runner.createEnvironmentSandbox(runCtx, run, db.Environment{UUID: work.EnvironmentUUID, ExternalID: work.EnvironmentExternalID, Config: []byte(`{}`)}, &work, nil)
			run.end(runCtx, err)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("create err = %v, want Canceled", err)
			}
			if err := <-released; err != nil {
				t.Fatal(err)
			}
			live, found, err := database.GetPendingEnvironmentSandboxForWork(ctx, work)
			if err != nil || !found || live.UUID != next.UUID || live.ProviderSandboxID == nil || *live.ProviderSandboxID != tc.replacementID {
				t.Fatalf("live replacement = (%t, %+v, %v)", found, live, err)
			}
			provider.mu.Lock()
			kills := append([]string(nil), provider.kills...)
			provider.mu.Unlock()
			if !slices.Equal(kills, tc.wantKills) {
				t.Fatalf("%s: kills = %v, want %v", tc.name, kills, tc.wantKills)
			}
		})
	}
}

func TestS2PostCreateCommitUncertainAndDeferredKillPostgres(t *testing.T) {
	ctx := t.Context()

	t.Run("commit_uncertain_stopping_nil_provider_kills_orphan", func(t *testing.T) {
		database := preparationTestDatabase(t)
		work := preparationTestWork(t, database)
		record, err := database.CreateEnvironmentSandbox(ctx, db.EnvironmentSandbox{
			UUID: uuid.NewV4().String(), ExternalID: "envsbx_" + uuid.NewV4().String(),
			OrganizationUUID: work.OrganizationUUID, WorkspaceUUID: work.WorkspaceUUID,
			EnvironmentUUID: work.EnvironmentUUID, EnvironmentExternalID: work.EnvironmentExternalID,
			WorkUUID: &work.UUID, WorkExternalID: &work.ExternalID,
			Provider: "e2b", Template: "fixture", State: "creating", Metadata: []byte(`{}`), CreatedAt: time.Now().UTC(),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := database.SQLDB().ExecContext(ctx, `UPDATE environment_sandboxes SET state='stopping', phase_state='stopping', stop_reason='session_archived' WHERE uuid=$1`, record.UUID); err != nil {
			t.Fatal(err)
		}
		provider := &preparationTestProvider{}
		runner := &Runner{db: database, provider: provider, logger: logging.LoggerOrDefault(nil), failCleanupBudget: 150 * time.Millisecond}
		stopped := runner.failCreatedSandboxAttempt(ctx, record, &work, "orphan-commit-uncertain-stopping", errors.New("commit lost"), sandboxBindCommitUncertain)
		provider.mu.Lock()
		kills := append([]string(nil), provider.kills...)
		provider.mu.Unlock()
		if !stopped || !slices.Equal(kills, []string{"orphan-commit-uncertain-stopping"}) {
			t.Fatalf("stopped=%t kills=%v, want true/[orphan-commit-uncertain-stopping]", stopped, kills)
		}
	})

	t.Run("commit_uncertain_db_lock_timeout_kills_orphan", func(t *testing.T) {
		database := preparationTestDatabase(t)
		work := preparationTestWork(t, database)
		record, err := database.CreateEnvironmentSandbox(ctx, db.EnvironmentSandbox{
			UUID: uuid.NewV4().String(), ExternalID: "envsbx_" + uuid.NewV4().String(),
			OrganizationUUID: work.OrganizationUUID, WorkspaceUUID: work.WorkspaceUUID,
			EnvironmentUUID: work.EnvironmentUUID, EnvironmentExternalID: work.EnvironmentExternalID,
			WorkUUID: &work.UUID, WorkExternalID: &work.ExternalID,
			Provider: "e2b", Template: "fixture", State: "creating", Metadata: []byte(`{}`), CreatedAt: time.Now().UTC(),
		})
		if err != nil {
			t.Fatal(err)
		}
		tx, err := database.SQLDB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.ExecContext(ctx, `SELECT uuid FROM sessions WHERE uuid=$1 FOR UPDATE`, work.SessionUUID); err != nil {
			t.Fatal(err)
		}
		provider := &preparationTestProvider{}
		runner := &Runner{db: database, provider: provider, logger: logging.LoggerOrDefault(nil), failCleanupBudget: 80 * time.Millisecond}
		runner.failCreatedSandboxAttempt(ctx, record, &work, "orphan-commit-uncertain-timeout", errors.New("commit EOF"), sandboxBindCommitUncertain)
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		provider.mu.Lock()
		kills := append([]string(nil), provider.kills...)
		provider.mu.Unlock()
		if !slices.Equal(kills, []string{"orphan-commit-uncertain-timeout"}) {
			t.Fatalf("kills = %v, want [orphan-commit-uncertain-timeout]", kills)
		}
	})

	t.Run("failed_kill_defers_to_stopping_and_blocks_claim_until_reclaimed", func(t *testing.T) {
		database := preparationTestDatabase(t)
		work := preparationTestWork(t, database)
		record := preparationTestSandbox(t, database, work)
		if _, err := database.SQLDB().ExecContext(ctx, `INSERT INTO code_sessions(external_id,organization_uuid,workspace_uuid,session_uuid,session_external_id,environment_uuid,environment_external_id,metadata,current_worker_epoch) SELECT 'cse_s2_defer',organization_uuid,workspace_uuid,uuid,external_id,environment_uuid,environment_external_id,'{"config":{"worker_transport":"claim"}}',1 FROM sessions WHERE uuid=$1`, work.SessionUUID); err != nil {
			t.Fatal(err)
		}
		scope := "organization"
		if _, err := database.CreateEnvironment(ctx, db.Environment{
			UUID: work.EnvironmentUUID, ExternalID: work.EnvironmentExternalID,
			OrganizationUUID: work.OrganizationUUID, WorkspaceUUID: work.WorkspaceUUID,
			CreatedByAPIKeyUUID: uuid.NewV4().String(), Name: "s2-defer",
			Config: []byte(`{"type":"cloud","networking":{"type":"unrestricted"}}`), Metadata: []byte(`{}`),
			Scope: &scope, Provider: "e2b", ResolvedTemplate: "fixture", CreatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}
		provider := &preparationTestProvider{killErr: errors.New("e2b 503 unavailable")}
		runner := &Runner{db: database, provider: provider, logger: logging.LoggerOrDefault(nil), failCleanupBudget: 250 * time.Millisecond}
		runner.failCreatedSandbox(ctx, record, &work, *record.ProviderSandboxID, errors.New("mount failed"))

		var sbxState, workState string
		var stopReason *string
		if err := database.SQLDB().QueryRowContext(ctx, `SELECT s.state, s.stop_reason, w.state FROM environment_sandboxes s JOIN environment_work w ON w.uuid=s.work_uuid WHERE s.uuid=$1`, record.UUID).Scan(&sbxState, &stopReason, &workState); err != nil {
			t.Fatal(err)
		}
		if sbxState != "stopping" || stopReason == nil || *stopReason != "creation_failed" || workState != "queued" {
			t.Fatalf("after failed kill: sbx=%q stopReason=%v work=%q, want stopping/creation_failed/queued", sbxState, stopReason, workState)
		}
		if _, err := database.SQLDB().ExecContext(ctx, `UPDATE environment_work SET claim_expires_at = NOW() - INTERVAL '1 second' WHERE uuid=$1`, work.UUID); err != nil {
			t.Fatal(err)
		}
		claimed, err := database.PollNextEnvironmentWork(ctx, "worker-s2", 30*time.Second)
		if err == nil && claimed != nil && claimed.UUID == work.UUID {
			t.Fatalf("work %s claimed while failed-kill sandbox is still stopping", work.UUID)
		}
		candidates, err := database.ListSandboxReclaimCandidates(ctx, time.Now().UTC(), "", 50, false)
		if err != nil {
			t.Fatal(err)
		}
		foundCandidate := false
		for _, c := range candidates {
			if c.SandboxUUID == record.UUID && c.Reclaiming {
				foundCandidate = true
			}
		}
		if !foundCandidate {
			t.Fatalf("stopping sandbox %s missing from reclaim candidates: %+v", record.UUID, candidates)
		}
		if completed, err := database.CompleteSandboxReclamation(ctx, db.SandboxReclaimTarget{
			OrganizationUUID: work.OrganizationUUID, WorkspaceUUID: work.WorkspaceUUID,
			SandboxUUID: record.UUID, ProviderSandboxID: *record.ProviderSandboxID,
		}); err != nil || !completed {
			t.Fatalf("CompleteSandboxReclamation = (%t, %v)", completed, err)
		}
		claimed, err = database.PollNextEnvironmentWork(ctx, "worker-s2", 30*time.Second)
		if err != nil || claimed == nil || claimed.UUID != work.UUID {
			t.Fatalf("PollNextEnvironmentWork after reclamation = (%+v, %v), want %s", claimed, err, work.UUID)
		}
	})
}
