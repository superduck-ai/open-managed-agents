package environments

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
	"github.com/superduck-ai/open-managed-agents/internal/riverjobs"
	"github.com/superduck-ai/open-managed-agents/internal/runtime/e2bruntime"
)

const (
	SandboxLifecycleQueue        = "sandbox_lifecycle"
	lifecycleBatchSize           = 100
	sandboxSweepID               = "sandbox_lifecycle_sweep"
	sandboxSweepCron             = "* * * * *"
	sandboxSweepTimezone         = "UTC"
	removalReclaimConcurrency    = 4
	removalReclaimTimeout        = 30 * time.Second
	removalRetryTimeout          = 5 * time.Second
	orphanedPoolLeaseGrace       = 30 * time.Second
	expiredRunningReconcileGrace = 5 * time.Second
	stalePoolReservationGrace    = 3 * time.Minute
)

type SandboxLifecycle struct {
	database        *db.DB
	provider        *e2bruntime.E2BProvider
	cfg             config.SandboxLifecycleConfig
	logger          *slog.Logger
	client          *river.Client[*sql.Tx]
	removalReclaims chan struct{}
}

func NewSandboxLifecycle(database *db.DB, provider *e2bruntime.E2BProvider, cfg config.SandboxLifecycleConfig, logger *slog.Logger) *SandboxLifecycle {
	return &SandboxLifecycle{database: database, provider: provider, cfg: cfg, logger: logging.LoggerOrDefault(logger), removalReclaims: make(chan struct{}, removalReclaimConcurrency)}
}

type sandboxSweepArgs struct{}

func (sandboxSweepArgs) Kind() string { return sandboxSweepID }

type sandboxReclaimArgs struct {
	OrganizationUUID string `json:"organization_uuid"`
	WorkspaceUUID    string `json:"workspace_uuid"`
	SandboxUUID      string `json:"sandbox_uuid"`
}

func (sandboxReclaimArgs) Kind() string { return "sandbox_reclaim" }
func (sandboxReclaimArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: SandboxLifecycleQueue, UniqueOpts: lifecycleUniqueOpts()}
}

func (l *SandboxLifecycle) Register(workers *river.Workers) {
	river.AddWorker(workers, &sandboxSweepWorker{lifecycle: l})
	river.AddWorker(workers, &sandboxReclaimWorker{lifecycle: l})
}

// Configure upserts a single cluster-wide cron; policy is read by workers at execution time.
func (l *SandboxLifecycle) Configure(ctx context.Context, client *river.Client[*sql.Tx]) error {
	l.client = client
	existing, err := client.DurablePeriodicJobGet(ctx, sandboxSweepID)
	if err != nil && !errors.Is(err, river.ErrNotFound) {
		return err
	}
	if err == nil && riverjobs.MatchesActiveCron(existing, sandboxSweepArgs{}.Kind(), SandboxLifecycleQueue, sandboxSweepCron, sandboxSweepTimezone) {
		return nil
	}
	_, err = client.DurablePeriodicJobUpsert(ctx, &river.DurablePeriodicJobUpsertOpts{
		ID: sandboxSweepID, Kind: sandboxSweepArgs{}.Kind(), Queue: SandboxLifecycleQueue,
		Schedule: &river.DurablePeriodicJobSchedule{CronExpression: sandboxSweepCron, CronTimezone: sandboxSweepTimezone},
	})
	return err
}

func (l *SandboxLifecycle) EnqueueRemovedSession(ctx context.Context, session db.Session) error {
	targets, err := l.database.ListRemovedSessionSandboxes(ctx, session.OrganizationUUID, session.WorkspaceUUID, session.UUID)
	if err != nil {
		return err
	}
	var failures []error
	for _, target := range targets {
		select {
		case l.removalReclaims <- struct{}{}:
			go l.reclaimRemovedSandbox(context.WithoutCancel(ctx), target)
		default:
			if err := l.enqueueRemovalRetry(ctx, target); err != nil {
				failures = append(failures, err)
			}
		}
	}
	return errors.Join(failures...)
}

func (l *SandboxLifecycle) reclaimRemovedSandbox(parent context.Context, target db.SandboxReclaimTarget) {
	defer func() { <-l.removalReclaims }()
	ctx, cancel := context.WithTimeout(parent, removalReclaimTimeout)
	defer cancel()
	if err := l.Reclaim(ctx, target); err != nil {
		retryCtx, retryCancel := context.WithTimeout(parent, removalRetryTimeout)
		defer retryCancel()
		failure := errors.Join(err, l.enqueueRemovalRetry(retryCtx, target))
		l.logger.WarnContext(retryCtx, "removed sandbox reclamation deferred", "sandbox_id", target.SandboxUUID,
			"organization_id", target.OrganizationUUID, "workspace_id", target.WorkspaceUUID, "error", failure)
	}
}

func (l *SandboxLifecycle) enqueueRemovalRetry(ctx context.Context, target db.SandboxReclaimTarget) error {
	if l.client == nil {
		return errors.New("sandbox lifecycle River client is not configured")
	}
	return enqueueSandboxReclaim(ctx, l.client, target)
}

func enqueueSandboxReclaim(ctx context.Context, client *river.Client[*sql.Tx], target db.SandboxReclaimTarget) error {
	_, err := client.Insert(ctx, sandboxReclaimArgsForTarget(target), nil)
	return err
}

func sandboxReclaimArgsForTarget(target db.SandboxReclaimTarget) sandboxReclaimArgs {
	return sandboxReclaimArgs{OrganizationUUID: target.OrganizationUUID, WorkspaceUUID: target.WorkspaceUUID, SandboxUUID: target.SandboxUUID}
}

func (l *SandboxLifecycle) allowsNewClaims() bool {
	return l.cfg.Enabled && !l.cfg.DryRun
}

func (l *SandboxLifecycle) Reclaim(ctx context.Context, target db.SandboxReclaimTarget) error {
	cutoff := time.Now().UTC().Add(-l.cfg.IdleTimeout)
	claimed, ok, err := l.database.BeginSandboxReclamation(ctx, target, cutoff, l.allowsNewClaims())
	if err != nil {
		return err
	}
	if !ok {
		l.logger.DebugContext(ctx, "sandbox reclamation skipped", "reason", "target_missing_or_ineligible",
			"organization_id", target.OrganizationUUID,
			"workspace_id", target.WorkspaceUUID, "sandbox_id", target.SandboxUUID)
		return nil
	}
	if err := l.provider.Kill(ctx, claimed.ProviderSandboxID); err != nil {
		return err
	}
	completed, err := l.database.CompleteSandboxReclamation(ctx, claimed)
	if err != nil {
		return err
	}
	if !completed {
		l.logger.DebugContext(ctx, "sandbox reclamation completion skipped", "reason", "target_missing_or_already_completed",
			"organization_id", claimed.OrganizationUUID,
			"workspace_id", claimed.WorkspaceUUID, "sandbox_id", claimed.SandboxUUID)
		return nil
	}
	l.logger.InfoContext(ctx, "sandbox reclaimed", "organization_id", claimed.OrganizationUUID,
		"workspace_id", claimed.WorkspaceUUID, "sandbox_id", claimed.SandboxUUID)
	return nil
}

type sandboxSweepWorker struct {
	river.WorkerDefaults[sandboxSweepArgs]
	lifecycle *SandboxLifecycle
}

const (
	poolSweepBudget          = 45 * time.Second
	poolSweepReconcileBudget = 15 * time.Second
	poolSweepKillTimeout     = 10 * time.Second
)

func (w *sandboxSweepWorker) Work(ctx context.Context, _ *river.Job[sandboxSweepArgs]) error {
	client := river.ClientFromContext[*sql.Tx](ctx)
	if err := w.lifecycle.enqueueReclaims(ctx, client); err != nil {
		return err
	}
	if err := w.lifecycle.reclaimPooledSandboxes(ctx); err != nil {
		w.lifecycle.logger.WarnContext(ctx, "reclaim pooled sandboxes", "error", err)
	}
	return nil
}

type poolSweepStore interface {
	ReconcileExpiredRunningSandboxes(ctx context.Context, cutoff time.Time, limit int) (int, error)
	ListStalePoolReservations(ctx context.Context, cutoff time.Time, limit int) ([]db.StalePoolReservation, error)
	RecordOrphanDrainingPoolSandbox(ctx context.Context, key db.SandboxPoolKey, providerSandboxID string) error
	RetireStalePoolReservation(ctx context.Context, organizationUUID, workspaceUUID, sandboxUUID string) (bool, error)
	ClaimOrphanedLeasedPooledSandboxes(ctx context.Context, cutoff time.Time, limit int) ([]db.SandboxPoolEntry, error)
	ClaimExpiredPooledSandboxes(ctx context.Context, cutoff time.Time, limit int) ([]db.SandboxPoolEntry, error)
	ListDrainingPooledSandboxes(ctx context.Context, limit int) ([]db.SandboxPoolEntry, error)
	TouchDrainingPoolSandbox(ctx context.Context, organizationUUID, workspaceUUID, providerSandboxID string) error
	MarkPoolSandboxDestroyedByProviderID(ctx context.Context, organizationUUID, workspaceUUID, providerSandboxID string) error
}

type poolSweepProvider interface {
	Kill(ctx context.Context, sandboxID string) error
	FindSandboxesByMetadata(ctx context.Context, metadata map[string]string) ([]string, error)
}

func (l *SandboxLifecycle) destroyPooledEntriesWith(ctx context.Context, store poolSweepStore, provider poolSweepProvider, entries []db.SandboxPoolEntry) {
	for _, entry := range entries {
		if ctx.Err() != nil {
			return
		}
		killCtx, cancel := context.WithTimeout(ctx, poolSweepKillTimeout)
		killErr := provider.Kill(killCtx, entry.ProviderSandboxID)
		cancel()
		if killErr != nil {
			l.logger.WarnContext(ctx, "kill pooled sandbox during sweep", "provider_sandbox_id", entry.ProviderSandboxID, "error", killErr)
			touchCtx, touchCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			if touchErr := store.TouchDrainingPoolSandbox(touchCtx, entry.OrganizationUUID, entry.WorkspaceUUID, entry.ProviderSandboxID); touchErr != nil {
				l.logger.WarnContext(ctx, "backoff draining pooled sandbox", "provider_sandbox_id", entry.ProviderSandboxID, "error", touchErr)
			}
			touchCancel()
			continue
		}
		markCtx, markCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		if markErr := store.MarkPoolSandboxDestroyedByProviderID(markCtx, entry.OrganizationUUID, entry.WorkspaceUUID, entry.ProviderSandboxID); markErr != nil {
			l.logger.WarnContext(ctx, "mark pooled sandbox destroyed", "provider_sandbox_id", entry.ProviderSandboxID, "error", markErr)
		}
		markCancel()
	}
}

func (l *SandboxLifecycle) reconcileStalePoolReservations(ctx context.Context, store poolSweepStore, provider poolSweepProvider, budget time.Duration) {
	reconcileCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	reservations, err := store.ListStalePoolReservations(reconcileCtx, time.Now().UTC().Add(-stalePoolReservationGrace), lifecycleBatchSize)
	if err != nil {
		l.logger.WarnContext(reconcileCtx, "list stale pool reservations", "error", err)
		return
	}
	for _, res := range reservations {
		if reconcileCtx.Err() != nil {
			return
		}
		lookupCtx, lookupCancel := context.WithTimeout(reconcileCtx, poolSweepKillTimeout)
		providerIDs, findErr := provider.FindSandboxesByMetadata(lookupCtx, map[string]string{"oma_sandbox_uuid": res.SandboxUUID})
		lookupCancel()
		if findErr != nil {
			l.logger.WarnContext(reconcileCtx, "reconcile stale pool reservation lookup failed", "sandbox_id", res.SandboxUUID, "error", findErr)
			continue
		}
		allEnqueued := true
		for _, providerID := range providerIDs {
			drainCtx, drainCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			drainErr := store.RecordOrphanDrainingPoolSandbox(drainCtx, res.PoolKey(), providerID)
			drainCancel()
			if drainErr != nil {
				l.logger.WarnContext(reconcileCtx, "enqueue stale pool reservation orphan for drain", "sandbox_id", res.SandboxUUID, "provider_sandbox_id", providerID, "error", drainErr)
				allEnqueued = false
			}
		}
		if !allEnqueued {
			continue
		}
		retireCtx, retireCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		if _, retireErr := store.RetireStalePoolReservation(retireCtx, res.OrganizationUUID, res.WorkspaceUUID, res.SandboxUUID); retireErr != nil {
			l.logger.WarnContext(reconcileCtx, "retire stale pool reservation", "sandbox_id", res.SandboxUUID, "error", retireErr)
		}
		retireCancel()
	}
}

func (l *SandboxLifecycle) reclaimPooledSandboxes(ctx context.Context) error {
	return l.reclaimPooledSandboxesWith(ctx, l.database, l.provider)
}

func (l *SandboxLifecycle) reclaimPooledSandboxesWith(ctx context.Context, store poolSweepStore, provider poolSweepProvider) error {
	return l.reclaimPooledSandboxesWithBudgets(ctx, store, provider, poolSweepBudget, poolSweepReconcileBudget)
}

func (l *SandboxLifecycle) reclaimPooledSandboxesWithBudgets(ctx context.Context, store poolSweepStore, provider poolSweepProvider, sweepBudget, reconcileBudget time.Duration) error {
	sweepCtx, cancel := context.WithTimeout(ctx, sweepBudget)
	defer cancel()
	if !l.cfg.DryRun && (l.cfg.IdlePauseEnabled || l.cfg.PoolEnabled) {
		if _, err := store.ReconcileExpiredRunningSandboxes(sweepCtx, time.Now().UTC().Add(-expiredRunningReconcileGrace), lifecycleBatchSize); err != nil {
			l.logger.WarnContext(sweepCtx, "reconcile expired running sandboxes", "error", err)
		}
	}
	l.reconcileStalePoolReservations(sweepCtx, store, provider, reconcileBudget)
	if sweepCtx.Err() != nil {
		return sweepCtx.Err()
	}
	if _, err := store.ClaimOrphanedLeasedPooledSandboxes(sweepCtx, time.Now().UTC().Add(-orphanedPoolLeaseGrace), lifecycleBatchSize); err != nil {
		return err
	}
	if !l.cfg.DryRun && l.cfg.PoolIdleTTL > 0 {
		if _, err := store.ClaimExpiredPooledSandboxes(sweepCtx, time.Now().UTC().Add(-l.cfg.PoolIdleTTL), lifecycleBatchSize); err != nil {
			return err
		}
	}
	draining, err := store.ListDrainingPooledSandboxes(sweepCtx, lifecycleBatchSize)
	if err != nil {
		return err
	}
	l.destroyPooledEntriesWith(sweepCtx, store, provider, draining)
	return nil
}

const dryRunCandidateSampleLimit = 10

type reclaimCandidateLister func(ctx context.Context, after string) ([]db.SandboxReclaimTarget, error)

type reclaimJobInserter func(ctx context.Context, jobs []river.InsertManyParams) error

type dryRunReclaimCandidates struct {
	count      int
	workspaces map[string]struct{}
	samples    []string
}

func (c *dryRunReclaimCandidates) add(target db.SandboxReclaimTarget) {
	c.count++
	if c.workspaces == nil {
		c.workspaces = make(map[string]struct{})
	}
	c.workspaces[target.WorkspaceUUID] = struct{}{}
	if len(c.samples) < dryRunCandidateSampleLimit {
		c.samples = append(c.samples, target.SandboxUUID)
	}
}

func (l *SandboxLifecycle) enqueueReclaims(ctx context.Context, client *river.Client[*sql.Tx]) error {
	list := func(ctx context.Context, after string) ([]db.SandboxReclaimTarget, error) {
		return l.database.ListSandboxReclaimCandidates(ctx, time.Now().UTC().Add(-l.cfg.IdleTimeout), after, lifecycleBatchSize, l.cfg.Enabled)
	}
	insert := func(ctx context.Context, jobs []river.InsertManyParams) error {
		_, err := client.InsertMany(ctx, jobs)
		return err
	}
	return l.sweepReclaimCandidates(ctx, list, insert)
}

func (l *SandboxLifecycle) sweepReclaimCandidates(ctx context.Context, list reclaimCandidateLister, insert reclaimJobInserter) error {
	var dryRun dryRunReclaimCandidates
	after := ""
	for {
		targets, err := list(ctx, after)
		if err != nil {
			return err
		}
		jobs := make([]river.InsertManyParams, 0, len(targets))
		for _, target := range targets {
			if !l.allowsNewClaims() && !target.Reclaiming && !target.Orphan {
				if l.cfg.Enabled && l.cfg.DryRun {
					dryRun.add(target)
				}
				continue
			}
			jobs = append(jobs, river.InsertManyParams{Args: sandboxReclaimArgsForTarget(target)})
		}
		if len(jobs) > 0 {
			if err := insert(ctx, jobs); err != nil {
				return err
			}
		}
		if len(targets) < lifecycleBatchSize {
			l.logDryRunReclaimCandidates(ctx, dryRun)
			return nil
		}
		after = targets[len(targets)-1].SandboxUUID
	}
}

func (l *SandboxLifecycle) logDryRunReclaimCandidates(ctx context.Context, candidates dryRunReclaimCandidates) {
	if candidates.count == 0 {
		return
	}
	l.logger.InfoContext(ctx, "idle sandbox reclaim candidates", "candidate_count", candidates.count,
		"workspace_count", len(candidates.workspaces), "sample_sandbox_ids", candidates.samples,
		"idle_timeout", l.cfg.IdleTimeout)
}

type sandboxReclaimWorker struct {
	river.WorkerDefaults[sandboxReclaimArgs]
	lifecycle *SandboxLifecycle
}

func (w *sandboxReclaimWorker) Work(ctx context.Context, job *river.Job[sandboxReclaimArgs]) error {
	return w.lifecycle.Reclaim(ctx, db.SandboxReclaimTarget{OrganizationUUID: job.Args.OrganizationUUID, WorkspaceUUID: job.Args.WorkspaceUUID, SandboxUUID: job.Args.SandboxUUID})
}

// Completed no-op jobs must not suppress a later idle period.
func lifecycleUniqueOpts() river.UniqueOpts {
	return river.UniqueOpts{ByArgs: true, ByState: []rivertype.JobState{
		rivertype.JobStateAvailable, rivertype.JobStatePending, rivertype.JobStateRunning,
		rivertype.JobStateRetryable, rivertype.JobStateScheduled,
	}}
}
