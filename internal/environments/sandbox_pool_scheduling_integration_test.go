//go:build integration

package environments

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
)

type schedulingProvider struct {
	preparationTestProvider
	created atomic.Int64
}

func (p *schedulingProvider) Create(context.Context, db.Environment, *db.EnvironmentWork, e2bruntime.Resolution) (e2bruntime.Sandbox, error) {
	p.created.Add(1)
	time.Sleep(10 * time.Millisecond)
	return e2bruntime.Sandbox{ID: uuid.NewV4().String()}, nil
}

func (*schedulingProvider) SetTimeout(context.Context, string, time.Duration) error { return nil }

func (*schedulingProvider) RunCommand(context.Context, string, e2bruntime.CommandRequest) (e2bruntime.CommandResult, error) {
	return e2bruntime.CommandResult{}, nil
}

func schedulingRunner(database *db.DB, provider *schedulingProvider, capacity int) *Runner {
	var cfg config.Config
	cfg.EnvironmentRunner.AgentMode = "brain"
	cfg.SandboxLifecycle = config.SandboxLifecycleConfig{PoolEnabled: true, IdlePauseEnabled: true, PoolMaxActivePerEnv: capacity, PoolMaxIdlePerEnv: capacity, PoolMaxConcurrentCreates: 2}
	return &Runner{db: database, provider: provider, cfg: cfg, logger: logging.LoggerOrDefault(nil)}
}

func schedulingRecord(t testing.TB, database *db.DB, work db.EnvironmentWork) db.EnvironmentSandbox {
	t.Helper()
	id := uuid.NewV4().String()
	record, err := database.CreateEnvironmentSandbox(t.Context(), db.EnvironmentSandbox{
		UUID: id, ExternalID: "envsbx_" + id, OrganizationUUID: work.OrganizationUUID, WorkspaceUUID: work.WorkspaceUUID,
		EnvironmentUUID: work.EnvironmentUUID, EnvironmentExternalID: work.EnvironmentExternalID,
		Provider: "e2b", Template: "fixture", State: "creating", Metadata: []byte("{}"), CreatedAt: time.Now().UTC(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return record
}

func scheduleSandbox(ctx context.Context, r *Runner, work db.EnvironmentWork, record *db.EnvironmentSandbox) error {
	result, err := r.provisionOrAcquireProviderSandbox(ctx, record, db.Environment{UUID: work.EnvironmentUUID, Config: []byte("{}")}, &work, e2bruntime.Resolution{Template: record.Template}, true)
	if err != nil {
		return err
	}
	record.ProviderSandboxID = &result.providerSandboxID
	record.State = "running"
	return r.db.UpdateEnvironmentSandboxState(ctx, work.WorkspaceUUID, record.ExternalID, record.State, record.ProviderSandboxID, nil, nil)
}

func TestFullPoolMakesProgressAfterPrivatePause(t *testing.T) {
	database := preparationTestDatabase(t)
	work := preparationTestWork(t, database)
	provider := new(schedulingProvider)
	first := schedulingRecord(t, database, work)
	if err := scheduleSandbox(t.Context(), schedulingRunner(database, provider, 1), work, &first); err != nil {
		t.Fatal(err)
	}
	pause := func() {
		t.Helper()
		startedAt, _, paused, err := database.TryPauseSandboxIfIdle(t.Context(), work.OrganizationUUID, work.WorkspaceUUID, first.UUID)
		if err != nil || !paused {
			t.Fatalf("pause: %v, %v", paused, err)
		}
		first.PhaseStartedAt = startedAt
		if _, err := database.FinishSandboxPause(t.Context(), first); err != nil {
			t.Fatal(err)
		}
	}
	pause()
	_, found, err := database.GetSandboxPoolEntryByUUID(t.Context(), work.OrganizationUUID, work.WorkspaceUUID, *first.PoolEntryUUID)
	if err != nil || !found {
		t.Fatal("missing paused entry", err)
	}
	stale := first
	stale.PoolEntryUUID = new(uuid.NewV4().String())
	if began, err := database.BeginSandboxDestruction(t.Context(), stale, "pool_evicted"); err != nil || began {
		t.Fatalf("stale lease eviction: %v %v", began, err)
	}
	runner := schedulingRunner(database, provider, 1)
	if _, err := runner.renewSessionSandbox(t.Context(), &first); err != nil {
		t.Fatal(err)
	}
	if began, err := database.BeginSandboxDestruction(t.Context(), first, "pool_evicted"); err != nil || began {
		t.Fatalf("resumed lease eviction: %v %v", began, err)
	}
	pause()
	second := schedulingRecord(t, database, work)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := scheduleSandbox(ctx, schedulingRunner(database, provider, 1), work, &second); err != nil {
		t.Fatal(err)
	}
	retired, err := database.GetEnvironmentSandboxByUUID(ctx, work.OrganizationUUID, work.WorkspaceUUID, first.UUID)
	if err != nil || retired.State != "stopped" {
		t.Fatalf("previous owner: %s %v", retired.State, err)
	}
	if _, err := runner.renewSessionSandbox(ctx, &first); !errors.Is(err, db.ErrSandboxNotRunning) {
		t.Fatalf("renew retired lease: %v", err)
	}
	if !slices.Equal(provider.kills, []string{*first.ProviderSandboxID}) || *second.ProviderSandboxID == *first.ProviderSandboxID {
		t.Fatalf("unsafe handoff: %v", provider.kills)
	}

}

func BenchmarkSandboxPoolScheduling(b *testing.B) {
	for _, n := range []int{500, 1000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			for range b.N {
				runPoolBurst(b, n)
			}
		})
	}
}

func runPoolBurst(b *testing.B, n int) {
	b.StopTimer()
	database := preparationTestDatabase(b)
	provider := new(schedulingProvider)
	runners := []*Runner{schedulingRunner(database, provider, 5), schedulingRunner(database, provider, 5)}
	works := make([]db.EnvironmentWork, 4)
	for i := range works {
		works[i] = db.EnvironmentWork{OrganizationUUID: uuid.NewV4().String(), WorkspaceUUID: uuid.NewV4().String(), EnvironmentUUID: uuid.NewV4().String(), EnvironmentExternalID: fmt.Sprintf("env_%d", i)}
	}
	start := make(chan struct{})
	wait := make([]time.Duration, n)
	var inUse sync.Map
	errs := make(chan error, n)
	var wg sync.WaitGroup
	ctx, cancel := context.WithTimeout(b.Context(), 150*time.Second)
	defer cancel()
	for i := range n {
		work := works[i%len(works)]
		record := schedulingRecord(b, database, work)
		runner := runners[(i/len(works))%len(runners)]
		wg.Go(func() {
			<-start
			since := time.Now()
			if err := scheduleSandbox(ctx, runner, work, &record); err != nil {
				errs <- err
				return
			}
			wait[i] = time.Since(since)
			if _, busy := inUse.LoadOrStore(*record.ProviderSandboxID, true); busy {
				errs <- fmt.Errorf("overlapping lease for %s", *record.ProviderSandboxID)
				return
			}
			time.Sleep(10 * time.Millisecond)
			inUse.Delete(*record.ProviderSandboxID)
			if ok, err := runner.ReleaseSandboxToPool(ctx, record); err != nil || !ok {
				errs <- fmt.Errorf("release: %t %w", ok, err)
			}
		})
	}
	b.StartTimer()
	close(start)
	wg.Wait()
	b.StopTimer()
	var maxCreated, leases, settled int
	err := database.SQLDB().QueryRowContext(ctx, `SELECT max(total), sum(leases), sum(settled) FROM (
        SELECT count(*) AS total, sum(lease_count) AS leases, count(*) FILTER (WHERE state IN ('idle_paused','destroyed')) AS settled
        FROM environment_sandbox_pool GROUP BY environment_uuid
    ) usage`).Scan(&maxCreated, &leases, &settled)
	if err != nil || maxCreated > 5 || leases != n || int64(settled) != provider.created.Load() {
		b.Fatalf("leases=%d settled=%d created=%d err=%v", leases, settled, provider.created.Load(), err)
	}
	b.ReportMetric(float64(maxCreated), "max-per-env")
	slices.Sort(wait)
	b.ReportMetric(float64(n-len(errs)), "completed")
	b.ReportMetric(float64(provider.created.Load()), "created")
	b.ReportMetric(float64(wait[n/2].Milliseconds()), "p50-ms")
	b.ReportMetric(float64(wait[n*95/100].Milliseconds()), "p95-ms")
	b.ReportMetric(float64(wait[n*99/100].Milliseconds()), "p99-ms")
	if len(errs) > 0 {
		b.Fatalf("%d failures, first: %v", len(errs), <-errs)
	}
}

func TestPoolReservationLimitsAndExpiry(t *testing.T) {
	database := preparationTestDatabase(t)
	work := preparationTestWork(t, database)
	ctx := t.Context()
	key := db.SandboxPoolKey{OrganizationUUID: work.OrganizationUUID, WorkspaceUUID: work.WorkspaceUUID, EnvironmentUUID: work.EnvironmentUUID, Template: "fixture", NetworkPolicyHash: "network"}
	first, second := schedulingRecord(t, database, work), schedulingRecord(t, database, work)
	if _, err := database.RegisterLeasedPoolSandbox(ctx, key, "unreserved", first.UUID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unreserved registration: %v", err)
	}
	reserve := func(id string, active, creates int, want bool) {
		t.Helper()
		if ok, _, err := database.TryReservePoolCreate(ctx, key, id, active, creates); err != nil || ok != want {
			t.Fatalf("reserved=%v want=%v error=%v", ok, want, err)
		}
	}
	reserve(first.UUID, 2, 1, true)
	reserve(second.UUID, 2, 1, false)
	reserve(second.UUID, 1, 2, false)
	if _, err := database.SQLDB().ExecContext(ctx, `UPDATE environment_sandboxes SET phase_started_at=NOW()-INTERVAL '4 minutes' WHERE uuid=$1`, first.UUID); err != nil {
		t.Fatal(err)
	}
	reserve(second.UUID, 1, 1, true)
	if _, err := database.RegisterLeasedPoolSandbox(ctx, key, "late", first.UUID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expired registration: %v", err)
	}
	if err := database.UpdateEnvironmentSandboxState(ctx, work.WorkspaceUUID, second.ExternalID, "failed", nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	third := schedulingRecord(t, database, work)
	reserve(third.UUID, 1, 1, true)
	if _, err := database.RegisterLeasedPoolSandbox(ctx, key, "fresh", third.UUID); err != nil {
		t.Fatal(err)
	}
	reserve(schedulingRecord(t, database, work).UUID, 1, 2, false)
}

func TestPoolReservationExcludesQueueTime(t *testing.T) {
	database := preparationTestDatabase(t)
	work := preparationTestWork(t, database)
	ctx := t.Context()
	key := db.SandboxPoolKey{OrganizationUUID: work.OrganizationUUID, WorkspaceUUID: work.WorkspaceUUID, EnvironmentUUID: work.EnvironmentUUID, Template: "fixture", NetworkPolicyHash: "network"}
	var preparing int64
	database.SetSandboxPhaseObserver(func(_ context.Context, delta db.SandboxPhaseDelta) { preparing += delta.PreparingMS })
	for _, reserve := range []bool{false, true} {
		record := schedulingRecord(t, database, work)
		if _, err := database.SQLDB().ExecContext(ctx, `UPDATE environment_sandboxes SET phase_started_at=NOW()-INTERVAL '1 minute', created_at=NOW()-INTERVAL '1 minute' WHERE uuid=$1`, record.UUID); err != nil {
			t.Fatal(err)
		}
		if reserve {
			if reserved, _, err := database.TryReservePoolCreate(ctx, key, record.UUID, 1, 1); err != nil || !reserved {
				t.Fatalf("reserve: %v %v", reserved, err)
			}
			if _, err := database.SQLDB().ExecContext(ctx, `UPDATE environment_sandboxes SET phase_started_at=phase_started_at-INTERVAL '2 seconds' WHERE uuid=$1`, record.UUID); err != nil {
				t.Fatal(err)
			}
		}
		if err := database.UpdateEnvironmentSandboxState(ctx, work.WorkspaceUUID, record.ExternalID, "failed", nil, nil, nil); err != nil {
			t.Fatal(err)
		}
		if !reserve && preparing != 0 || reserve && (preparing < 2000 || preparing > 5000) {
			t.Fatalf("reserved=%t preparing=%d", reserve, preparing)
		}
	}
}

func TestPoolReservationConcurrentRunners(t *testing.T) {
	for _, tc := range []struct{ runners, cap, creates int }{{1, 2, 5}, {2, 2, 5}, {2, 5, 2}} {
		t.Run(fmt.Sprintf("runners%d/cap%d/creates%d", tc.runners, tc.cap, tc.creates), func(t *testing.T) {
			database := preparationTestDatabase(t)
			work := preparationTestWork(t, database)
			key := db.SandboxPoolKey{OrganizationUUID: work.OrganizationUUID, WorkspaceUUID: work.WorkspaceUUID, EnvironmentUUID: work.EnvironmentUUID, Template: "fixture", NetworkPolicyHash: "network"}
			runners := make([]*Runner, tc.runners)
			for i := range runners {
				runners[i] = schedulingRunner(database, new(schedulingProvider), tc.cap)
				runners[i].cfg.SandboxLifecycle.PoolMaxConcurrentCreates = tc.creates
			}
			var wg sync.WaitGroup
			start := make(chan struct{})
			var reserved atomic.Int32
			for i := range 24 {
				record := schedulingRecord(t, database, work)
				runner := runners[i%len(runners)]
				wg.Go(func() {
					<-start
					_, ok, err := runner.tryPoolSlot(t.Context(), key, record.UUID)
					if err != nil {
						t.Error(err)
					}
					if ok {
						reserved.Add(1)
					}
				})
			}
			close(start)
			wg.Wait()
			if int(reserved.Load()) != min(tc.cap, tc.creates) {
				t.Fatalf("reserved %d", reserved.Load())
			}
		})
	}
}
