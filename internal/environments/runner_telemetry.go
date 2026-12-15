package environments

import (
	"context"
	"errors"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/errgroup"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/telemetry"
)

const (
	runnerTriggerQueue         = "queue"
	runnerTriggerStaleRecovery = "stale_recovery"
	runnerTriggerLazyMCP       = "lazy_mcp"
	runnerTriggerPrewarm       = "prewarm"
	runnerTriggerSyncCreate    = "sync_create"
)

type runnerInstruments struct {
	queueWait     metric.Float64Histogram
	runs          metric.Int64Counter
	runDuration   metric.Float64Histogram
	stageDuration metric.Float64Histogram
	sandboxEnsure metric.Float64Histogram
}

var runnerMetrics = telemetry.NewInstruments(func(meter metric.Meter) runnerInstruments {
	return runnerInstruments{
		queueWait:     telemetry.Histogram(meter, "oma.runner.queue_wait", "s", "Runner queue wait", telemetry.LongWaitBuckets()),
		runs:          telemetry.Counter(meter, "oma.runner.runs", "{run}", "Runner runs"),
		runDuration:   telemetry.Histogram(meter, "oma.runner.run.duration", "s", "Runner run duration", telemetry.LatencyBuckets()),
		stageDuration: telemetry.Histogram(meter, "oma.runner.stage.duration", "s", "Runner stage duration", telemetry.LatencyBuckets()),
		sandboxEnsure: telemetry.Histogram(meter, "oma.sandbox.ensure.duration", "s", "Session sandbox ensure duration", telemetry.LatencyBuckets()),
	}
})

type runnerRun struct {
	span      trace.Span
	sessionID string
	startedAt time.Time
	recovered bool
	trigger   string
	endRun    func(error)
	stage     string
	endStage  func(error)
}

func startRunnerRun(ctx context.Context, work db.EnvironmentWork) (context.Context, *runnerRun) {
	trigger := runnerTriggerQueue
	if work.State != "queued" {
		trigger = runnerTriggerStaleRecovery
	}
	ctx, span := telemetry.StartRoot(ctx, "oma.runner.run", work.TraceParent, runnerRunAttributes(work, trigger)...)
	now := time.Now()
	if trigger == runnerTriggerStaleRecovery {
		span.SetAttributes(staleRecoveryAttributes(work, now)...)
	} else if work.QueuedAt != nil {
		queueWait := now.Sub(*work.QueuedAt)
		span.SetAttributes(attribute.Float64("oma.runner.queue_wait_s", queueWait.Seconds()))
		telemetry.RecordWait(ctx, runnerMetrics.Get().queueWait, queueWait)
	}
	run := &runnerRun{span: span, sessionID: work.SessionExternalID, startedAt: now, trigger: trigger, endRun: func(err error) {
		telemetry.SetErrorStatus(span, err)
		span.End()
	}}
	return run.begin(ctx, "claim"), run
}

func startSandboxRun(ctx context.Context, work db.EnvironmentWork, trigger string) (context.Context, *runnerRun) {
	ctx, span := telemetry.Start(ctx, "oma.runner.run", runnerRunAttributes(work, trigger)...)
	run := &runnerRun{span: span, sessionID: work.SessionExternalID, startedAt: time.Now(), trigger: trigger, endRun: func(err error) {
		telemetry.SetErrorStatus(span, err)
		span.End()
	}}
	return run.begin(ctx, "prepare"), run
}

func startSessionSandboxRun(ctx context.Context, session db.Session, env db.Environment, trigger string) (context.Context, *runnerRun) {
	ctx, span := telemetry.Start(ctx, "oma.runner.run",
		telemetry.AttrSessionID.String(session.ExternalID),
		telemetry.AttrWorkspaceUUID.String(session.WorkspaceUUID),
		telemetry.AttrEnvironmentID.String(env.ExternalID),
		telemetry.AttrRunnerTrigger.String(trigger),
	)
	run := &runnerRun{span: span, sessionID: session.ExternalID, startedAt: time.Now(), trigger: trigger, endRun: func(err error) {
		telemetry.SetErrorStatus(span, err)
		span.End()
	}}
	return run.begin(ctx, "prepare"), run
}

func staleRecoveryAttributes(work db.EnvironmentWork, now time.Time) []attribute.KeyValue {
	attrs := []attribute.KeyValue{attribute.String("oma.environment_work.state", work.State)}
	if work.LatestHeartbeatAt != nil {
		attrs = append(attrs, attribute.Float64("oma.environment_work.heartbeat_age_s", now.Sub(*work.LatestHeartbeatAt).Seconds()))
	}
	return attrs
}

func runnerRunAttributes(work db.EnvironmentWork, trigger string) []attribute.KeyValue {
	return []attribute.KeyValue{
		telemetry.AttrWorkID.String(work.ExternalID),
		telemetry.AttrSessionID.String(work.SessionExternalID),
		telemetry.AttrWorkspaceUUID.String(work.WorkspaceUUID),
		telemetry.AttrEnvironmentID.String(work.EnvironmentExternalID),
		telemetry.AttrRunnerTrigger.String(trigger),
	}
}

func (r *runnerRun) begin(ctx context.Context, stage string) context.Context {
	r.closeStage(nil)
	ctx, r.endStage = r.startStage(ctx, stage)
	r.stage = stage
	return ctx
}

func (r *runnerRun) startStage(ctx context.Context, stage string) (context.Context, func(error)) {
	ctx, span := telemetry.Start(trace.ContextWithSpan(ctx, r.span), "oma.runner."+stage,
		telemetry.AttrStage.String(stage),
		telemetry.AttrSessionID.String(r.sessionID),
	)
	startedAt := time.Now()
	return ctx, func(err error) {
		runnerMetrics.Get().stageDuration.Record(ctx, time.Since(startedAt).Seconds(), metric.WithAttributes(
			telemetry.AttrRunnerTrigger.String(r.trigger), telemetry.AttrStage.String(stage), telemetry.AttrOutcome.String(telemetry.Outcome(err))))
		telemetry.SetErrorStatus(span, err)
		span.End()
	}
}

type runnerStage struct {
	name string
	run  func(context.Context) error
}

type runnerStageError struct {
	stage string
	err   error
}

func (e runnerStageError) Error() string {
	return e.err.Error()
}

func (r *runnerRun) parallel(ctx context.Context, stages []runnerStage) error {
	r.closeStage(nil)
	group, groupCtx := errgroup.WithContext(ctx)
	for _, stage := range stages {
		group.Go(func() error {
			stageCtx, end := r.startStage(groupCtx, stage.name)
			err := stage.run(stageCtx)
			end(err)
			if err != nil {
				return runnerStageError{stage: stage.name, err: err}
			}
			return nil
		})
	}
	var failed runnerStageError
	if errors.As(group.Wait(), &failed) {
		r.stage = failed.stage
		return failed.err
	}
	return nil
}

func (r *runnerRun) markTemplateSource(choice templateChoice) {
	r.span.SetAttributes(attribute.String("oma.environment.template_source", string(choice.source)))
	if choice.fallback != "" {
		r.span.SetAttributes(attribute.String("oma.environment.template_fallback", string(choice.fallback)))
	}
}

func (r *runnerRun) markRecovered(recovered bool) {
	if r.trigger == runnerTriggerLazyMCP || r.trigger == runnerTriggerPrewarm {
		recovered = false
	}
	r.recovered = recovered
	r.span.SetAttributes(telemetry.AttrRecovered.Bool(recovered))
}

func (r *runnerRun) end(ctx context.Context, err error) {
	failedStage := r.stage
	r.closeStage(err)
	if err != nil {
		r.span.SetAttributes(telemetry.AttrStage.String(failedStage))
	}
	if r.trigger != runnerTriggerPrewarm {
		attrs := metric.WithAttributes(telemetry.AttrRunnerTrigger.String(r.trigger), telemetry.AttrOutcome.String(telemetry.Outcome(err)), telemetry.AttrRecovered.Bool(r.recovered))
		instruments := runnerMetrics.Get()
		instruments.runs.Add(ctx, 1, attrs)
		instruments.runDuration.Record(ctx, time.Since(r.startedAt).Seconds(), attrs)
	}
	r.endRun(err)
}

func (r *runnerRun) closeStage(err error) {
	if r.endStage == nil {
		return
	}
	r.endStage(err)
	r.endStage = nil
}

func recordSandboxEnsure(ctx context.Context, trigger, outcome string, startedAt time.Time) {
	runnerMetrics.Get().sandboxEnsure.Record(ctx, time.Since(startedAt).Seconds(), metric.WithAttributes(telemetry.AttrRunnerTrigger.String(trigger), telemetry.AttrOutcome.String(outcome)))
}

func isRecoveryLaunch(preparation *managedAgentLaunchPreparation) bool {
	return preparation != nil && preparation.RecoveryCodeSessionID != ""
}
