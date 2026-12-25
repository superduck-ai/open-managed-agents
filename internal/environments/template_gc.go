package environments

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
	"github.com/superduck-ai/open-managed-agents/internal/riverjobs"
)

const (
	TemplateGCQueue               = "environment_template_gc"
	templateGCSweepID             = "environment_template_gc_sweep"
	templateGCSweepCron           = "*/5 * * * *"
	templateGCSweepTimezone       = "UTC"
	templateGCRetentionPeriod     = time.Hour
	templateGCRetryBaseBackoff    = 2 * time.Minute
	templateGCRetryMaxBackoff     = time.Hour
	templateGCBatchSize           = 20
	templateDeleteLeaseDuration   = 5 * time.Minute
	templateUnbindFenceDuration   = 5 * time.Minute
	templateCreatingSandboxWindow = 10 * time.Minute
	templateAgedBacklogAge        = 7 * 24 * time.Hour
	templateStaleBuildingGrace    = 15 * time.Minute
	templateDeleteErrorAttempts   = 5
)

type templateGCOptions struct {
	retentionPeriod  time.Duration
	retryBaseBackoff time.Duration
	retryMaxBackoff  time.Duration
	batchSize        int
}

func defaultTemplateGCOptions() templateGCOptions {
	return templateGCOptions{
		retentionPeriod: templateGCRetentionPeriod, retryBaseBackoff: templateGCRetryBaseBackoff,
		retryMaxBackoff: templateGCRetryMaxBackoff, batchSize: templateGCBatchSize,
	}
}

type TemplateGC struct {
	database        *db.DB
	deleter         templateDeleter
	enabled         bool
	options         templateGCOptions
	prebuildTimeout time.Duration
	apiURL          string
	eligible        []string
	defaultTemplate string
	logger          *slog.Logger
	now             func() time.Time
}

func NewTemplateGC(database *db.DB, cfg config.Config, logger *slog.Logger) *TemplateGC {
	apiURL := config.NormalizeEndpointURL(cfg.E2B.APIURL)
	deleter := newCubeSandboxTemplateDeleter(apiURL, cfg.E2B.APIKey, nil)
	return newTemplateGC(database, cfg, apiURL, deleter, defaultTemplateGCOptions(), logger)
}

func newTemplateGC(database *db.DB, cfg config.Config, apiURL string, deleter templateDeleter, options templateGCOptions, logger *slog.Logger) *TemplateGC {
	return &TemplateGC{
		database: database, deleter: deleter, enabled: cfg.EnvironmentPrebuilds.Enabled, options: options,
		prebuildTimeout: cfg.EnvironmentPrebuilds.Timeout, apiURL: apiURL, eligible: eligibleTemplateAPIURLs(apiURL),
		defaultTemplate: cfg.E2B.Template, logger: logging.LoggerOrDefault(logger),
		now: func() time.Time { return time.Now().UTC() },
	}
}

func eligibleTemplateAPIURLs(apiURL string) []string {
	if apiURL == "" {
		return nil
	}
	return []string{apiURL, ""}
}

type templateGCSweepArgs struct{}

func (templateGCSweepArgs) Kind() string { return templateGCSweepID }

type templateDeleteArgs struct {
	OrganizationUUID string `json:"organization_uuid"`
	WorkspaceUUID    string `json:"workspace_uuid"`
	TemplateRowUUID  string `json:"template_row_uuid"`
}

func (templateDeleteArgs) Kind() string { return "environment_template_delete" }
func (templateDeleteArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: TemplateGCQueue, MaxAttempts: 3, UniqueOpts: lifecycleUniqueOpts()}
}

func (gc *TemplateGC) Register(workers *river.Workers) {
	river.AddWorker(workers, &templateGCSweepWorker{gc: gc})
	river.AddWorker(workers, &templateDeleteWorker{gc: gc})
}

func (gc *TemplateGC) Configure(ctx context.Context, client *river.Client[*sql.Tx]) error {
	existing, err := client.DurablePeriodicJobGet(ctx, templateGCSweepID)
	if err != nil && !errors.Is(err, river.ErrNotFound) {
		return err
	}
	if err == nil && riverjobs.MatchesActiveCron(existing, templateGCSweepArgs{}.Kind(), TemplateGCQueue, templateGCSweepCron, templateGCSweepTimezone) {
		return nil
	}
	_, err = client.DurablePeriodicJobUpsert(ctx, &river.DurablePeriodicJobUpsertOpts{
		ID: templateGCSweepID, Kind: templateGCSweepArgs{}.Kind(), Queue: TemplateGCQueue,
		Schedule: &river.DurablePeriodicJobSchedule{CronExpression: templateGCSweepCron, CronTimezone: templateGCSweepTimezone},
	})
	return err
}

type templateGCSweepWorker struct {
	river.WorkerDefaults[templateGCSweepArgs]
	gc *TemplateGC
}

func (w *templateGCSweepWorker) Work(ctx context.Context, _ *river.Job[templateGCSweepArgs]) error {
	client := river.ClientFromContext[*sql.Tx](ctx)
	return w.gc.sweep(ctx, client.JobGet, func(ctx context.Context, jobs []river.InsertManyParams) error {
		_, err := client.InsertMany(ctx, jobs)
		return err
	})
}

type templateDeleteWorker struct {
	river.WorkerDefaults[templateDeleteArgs]
	gc *TemplateGC
}

func (w *templateDeleteWorker) Work(ctx context.Context, job *river.Job[templateDeleteArgs]) error {
	return w.gc.Reclaim(ctx, job.Args.WorkspaceUUID, job.Args.TemplateRowUUID)
}

type prebuildJobLookup func(ctx context.Context, id int64) (*rivertype.JobRow, error)

func (gc *TemplateGC) active() bool {
	return gc.enabled && len(gc.eligible) > 0
}

func (gc *TemplateGC) sweep(ctx context.Context, lookup prebuildJobLookup, insert reclaimJobInserter) error {
	if !gc.active() {
		return nil
	}
	now := gc.now()
	if err := gc.reconcile(ctx, lookup, now); err != nil {
		return err
	}
	due, err := gc.database.ListDuePrebuildTemplates(ctx, db.PrebuildTemplateDueQuery{
		EligibleAPIURLs: gc.eligible, Cutoff: now.Add(-gc.options.retentionPeriod), Now: now, Limit: gc.options.batchSize,
	})
	if err != nil {
		return err
	}
	if len(due) > 0 {
		jobs := make([]river.InsertManyParams, 0, len(due))
		for _, template := range due {
			jobs = append(jobs, river.InsertManyParams{Args: templateDeleteArgs{
				OrganizationUUID: template.OrganizationUUID, WorkspaceUUID: template.WorkspaceUUID, TemplateRowUUID: template.UUID,
			}})
		}
		if err := insert(ctx, jobs); err != nil {
			return err
		}
	}
	return gc.logAgedBacklog(ctx, now)
}

func (gc *TemplateGC) reconcile(ctx context.Context, lookup prebuildJobLookup, now time.Time) error {
	result, err := gc.database.ReconcilePrebuildTemplates(ctx, gc.options.batchSize, now)
	if err != nil {
		return err
	}
	stale, err := gc.reconcileStaleBuilding(ctx, lookup, now)
	if err != nil {
		return err
	}
	if result.Adopted+result.OrphanedActive+result.OrphanedBuilding+stale > 0 {
		gc.logger.InfoContext(ctx, "environment template gc reconciled", "adopted_count", result.Adopted,
			"orphaned_active_count", result.OrphanedActive, "orphaned_building_count", result.OrphanedBuilding+stale)
	}
	return nil
}

func (gc *TemplateGC) reconcileStaleBuilding(ctx context.Context, lookup prebuildJobLookup, now time.Time) (int64, error) {
	cutoff := now.Add(-max(gc.prebuildTimeout, time.Hour) - templateStaleBuildingGrace)
	candidates, err := gc.database.ListStaleBuildingPrebuildTemplates(ctx, cutoff, gc.options.batchSize)
	if err != nil {
		return 0, err
	}
	var marked int64
	for _, template := range candidates {
		orphaned, err := staleBuildingOrphaned(lookup(ctx, *template.BuildJobID))
		if err != nil {
			return marked, err
		}
		if !orphaned {
			continue
		}
		changed, err := gc.database.MarkStaleBuildingPrebuildTemplateOrphaned(ctx, template, now)
		if err != nil {
			return marked, err
		}
		if changed {
			marked++
		}
	}
	return marked, nil
}

func staleBuildingOrphaned(row *rivertype.JobRow, err error) (bool, error) {
	if errors.Is(err, river.ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return finalizedJobState(row.State), nil
}

func finalizedJobState(state rivertype.JobState) bool {
	return state == rivertype.JobStateCompleted || state == rivertype.JobStateCancelled || state == rivertype.JobStateDiscarded
}

func (gc *TemplateGC) logAgedBacklog(ctx context.Context, now time.Time) error {
	backlog, err := gc.database.CountAgedPendingPrebuildTemplates(ctx, gc.eligible, now.Add(-templateAgedBacklogAge))
	if err != nil || backlog.Count == 0 {
		return err
	}
	attrs := []any{"aged_count", backlog.Count}
	if backlog.OldestAgedAt != nil {
		attrs = append(attrs, "oldest_unreferenced_at", *backlog.OldestAgedAt)
	}
	gc.logger.WarnContext(ctx, "environment template gc aged backlog", attrs...)
	return nil
}

func (gc *TemplateGC) Reclaim(ctx context.Context, workspaceUUID, templateRowUUID string) error {
	if !gc.active() {
		return nil
	}
	now := gc.now()
	claim, err := gc.database.BeginTemplateReclamation(ctx, db.TemplateReclamationRequest{
		WorkspaceUUID: workspaceUUID, TemplateUUID: templateRowUUID, EligibleAPIURLs: gc.eligible, APIURL: gc.apiURL,
		Cutoff: now.Add(-gc.options.retentionPeriod), Now: now, LeaseUntil: now.Add(templateDeleteLeaseDuration),
		FenceUntil: now.Add(templateUnbindFenceDuration), CreatingAfter: now.Add(-templateCreatingSandboxWindow),
		Deletable: gc.deletable,
	})
	if err != nil {
		return err
	}
	if claim.Outcome != db.TemplateReclamationClaimed {
		gc.logSkipped(ctx, claim)
		return nil
	}
	status, deleteErr := gc.deleter.Delete(ctx, claim.Template.TemplateID)
	return gc.finish(ctx, claim.Template, classifyTemplateDelete(status, deleteErr))
}

func (gc *TemplateGC) deletable(templateID string) bool {
	return isDeletableCubeTemplateID(templateID, gc.defaultTemplate)
}

func isDeletableCubeTemplateID(templateID, configuredDefault string) bool {
	suffix, ok := strings.CutPrefix(templateID, "tpl-")
	if !ok || suffix == "" || templateID == config.DefaultE2BTemplate || (configuredDefault != "" && templateID == configuredDefault) {
		return false
	}
	for _, char := range templateID {
		if !(char == '-' || (char >= '0' && char <= '9') || (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z')) {
			return false
		}
	}
	return true
}

func (gc *TemplateGC) logSkipped(ctx context.Context, claim db.TemplateReclamation) {
	attrs := append(templateLogAttrs(claim.Template), "reason", string(claim.Outcome))
	switch claim.Outcome {
	case db.TemplateReclamationProtected:
		gc.logger.ErrorContext(ctx, "environment template reclamation refused protected template", attrs...)
	case db.TemplateReclamationCrossWorkspaceReference:
		gc.logger.ErrorContext(ctx, "environment template referenced by another workspace", attrs...)
	default:
		gc.logger.DebugContext(ctx, "environment template reclamation skipped", attrs...)
	}
}

func templateLogAttrs(template db.PrebuildTemplate) []any {
	return []any{"organization_id", template.OrganizationUUID, "workspace_id", template.WorkspaceUUID,
		"environment_id", template.EnvironmentUUID, "template_id", template.TemplateID,
		"template_row_id", template.UUID, "attempt_count", template.AttemptCount}
}

type templateDeleteOutcome string

const (
	templateDeleted           templateDeleteOutcome = "deleted"
	templateAbsent            templateDeleteOutcome = "absent"
	templateDeferredConflict  templateDeleteOutcome = "deferred_conflict"
	templateDeferredTransient templateDeleteOutcome = "deferred_transient"
	templateDeferredAuth      templateDeleteOutcome = "deferred_auth"
	templateDeleteFailed      templateDeleteOutcome = "failed"
)

type templateDeleteResult struct {
	outcome templateDeleteOutcome
	status  int
	reason  string
}

func classifyTemplateDelete(status int, err error) templateDeleteResult {
	if err != nil {
		reason := "provider request failed"
		if errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "Client.Timeout") {
			reason = "provider request timed out"
		}
		return templateDeleteResult{outcome: templateDeferredTransient, reason: reason}
	}
	result := templateDeleteResult{status: status, reason: "provider returned HTTP " + strconv.Itoa(status)}
	switch {
	case status >= 200 && status < 300:
		result.outcome, result.reason = templateDeleted, ""
	case status == 404:
		result.outcome = templateAbsent
	case status == 409:
		result.outcome = templateDeferredConflict
	case status == 400 || status == 405 || status == 501:
		result.outcome = templateDeleteFailed
	case status == 401 || status == 403 || (status >= 300 && status < 400):
		result.outcome = templateDeferredAuth
	default:
		result.outcome = templateDeferredTransient
	}
	return result
}

func templateRetryBackoff(base, maximum time.Duration, attempt int) time.Duration {
	shift := min(max(attempt-1, 0), 10)
	delay := base << shift
	if delay <= 0 || delay > maximum {
		return maximum
	}
	return delay
}

func (gc *TemplateGC) finish(ctx context.Context, claimed db.PrebuildTemplate, result templateDeleteResult) error {
	now := gc.now()
	update := db.TemplateReclamationResult{LastError: result.reason, Now: now}
	if result.status != 0 {
		update.HTTPStatus = &result.status
	}
	switch result.outcome {
	case templateDeleted, templateAbsent:
		update.State = db.PrebuildTemplateDeleted
	case templateDeleteFailed:
		update.State = db.PrebuildTemplateFailed
	default:
		delay := templateRetryBackoff(gc.options.retryBaseBackoff, gc.options.retryMaxBackoff, claimed.AttemptCount)
		if result.outcome == templateDeferredAuth {
			delay = gc.options.retryMaxBackoff
		}
		next := now.Add(delay)
		update.State, update.NextAttemptAt = db.PrebuildTemplatePendingDelete, &next
	}
	finished, err := gc.database.FinishTemplateReclamation(ctx, claimed, update)
	if err != nil {
		return err
	}
	gc.logOutcome(ctx, claimed, result, update, finished)
	return nil
}

func (gc *TemplateGC) logOutcome(ctx context.Context, claimed db.PrebuildTemplate, result templateDeleteResult, update db.TemplateReclamationResult, finished bool) {
	attrs := append(templateLogAttrs(claimed), "outcome", string(result.outcome), "http_status", result.status)
	if !finished {
		gc.logger.DebugContext(ctx, "environment template reclamation completion skipped", append(attrs, "reason", "attempt_superseded")...)
		return
	}
	if update.NextAttemptAt != nil {
		attrs = append(attrs, "next_attempt_at", *update.NextAttemptAt)
	}
	if result.reason != "" && result.outcome != templateAbsent {
		attrs = append(attrs, "error", result.reason)
	}
	level, message := templateOutcomeLog(claimed, result.outcome, update.Now)
	if result.outcome == templateDeferredConflict && claimed.UnreferencedAt != nil {
		attrs = append(attrs, "unreferenced_age_seconds", int64(update.Now.Sub(*claimed.UnreferencedAt).Seconds()))
	}
	gc.logger.Log(ctx, level, message, attrs...)
}

func templateOutcomeLog(claimed db.PrebuildTemplate, outcome templateDeleteOutcome, now time.Time) (slog.Level, string) {
	switch outcome {
	case templateDeleted:
		return slog.LevelInfo, "environment template reclaimed"
	case templateAbsent:
		return slog.LevelWarn, "environment template absent on provider"
	case templateDeferredConflict:
		if claimed.UnreferencedAt != nil && now.Sub(*claimed.UnreferencedAt) > templateAgedBacklogAge {
			return slog.LevelWarn, "environment template reclamation deferred"
		}
		return slog.LevelInfo, "environment template reclamation deferred"
	case templateDeferredAuth:
		return slog.LevelError, "environment template reclamation provider auth error"
	case templateDeleteFailed:
		return slog.LevelError, "environment template reclamation permanently failed"
	}
	if claimed.AttemptCount >= templateDeleteErrorAttempts {
		return slog.LevelError, "environment template reclamation retryable error"
	}
	return slog.LevelWarn, "environment template reclamation retryable error"
}
