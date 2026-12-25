package portgateway

import (
	"context"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/superduck-ai/open-managed-agents/internal/telemetry"
)

const sessionPortRoutePattern = "/session-port"

type gatewayInstruments struct {
	requests          metric.Int64Counter
	wakeDuration      metric.Float64Histogram
	wakeStageDuration metric.Float64Histogram
	wakeAttempts      metric.Int64Counter
}

var portGatewayMetrics = telemetry.NewInstruments(func(meter metric.Meter) gatewayInstruments {
	return gatewayInstruments{
		requests: telemetry.Counter(meter, "oma.session_port.requests", "{request}", "Session port gateway requests"),
		wakeDuration: telemetry.Histogram(meter, "oma.session_port.wake.duration", "s",
			"Session port gateway wake to tunnel online duration", telemetry.LatencyBuckets()),
		wakeStageDuration: telemetry.Histogram(meter, "oma.session_port.wake.stage.duration", "s",
			"Session port gateway wake stage duration", telemetry.LatencyBuckets()),
		wakeAttempts: telemetry.Counter(meter, "oma.session_port.wake.attempts", "{attempt}", "Session port sandbox wake attempts"),
	}
})

func markSessionPortRoute(r *http.Request) {
	if routeContext := chi.RouteContext(r.Context()); routeContext != nil {
		routeContext.RoutePatterns = append(routeContext.RoutePatterns, sessionPortRoutePattern)
	}
}

func annotateRequestSpan(r *http.Request, resolved target) {
	span := trace.SpanFromContext(r.Context())
	attrs := []attribute.KeyValue{
		telemetry.AttrOrganizationUUID.String(resolved.session.OrganizationUUID),
		telemetry.AttrWorkspaceUUID.String(resolved.session.WorkspaceUUID),
		telemetry.AttrProviderSandboxID.String(resolved.session.ProviderSandboxID),
		telemetry.AttrPort.Int(resolved.address.Port),
	}
	if routeContext := chi.RouteContext(r.Context()); routeContext != nil {
		routeContext.URLParams.Add("session_id", resolved.session.SessionExternalID)
		routeContext.URLParams.Add("code_session_id", resolved.session.CodeSessionExternalID)
	} else {
		attrs = append(attrs,
			telemetry.AttrSessionID.String(resolved.session.SessionExternalID),
			telemetry.AttrCodeSessionID.String(resolved.session.CodeSessionExternalID),
		)
	}
	span.SetAttributes(attrs...)
}

func targetSpanAttrs(resolved target) []attribute.KeyValue {
	return []attribute.KeyValue{
		telemetry.AttrOrganizationUUID.String(resolved.session.OrganizationUUID),
		telemetry.AttrWorkspaceUUID.String(resolved.session.WorkspaceUUID),
		telemetry.AttrSessionID.String(resolved.session.SessionExternalID),
		telemetry.AttrCodeSessionID.String(resolved.session.CodeSessionExternalID),
		telemetry.AttrProviderSandboxID.String(resolved.session.ProviderSandboxID),
		telemetry.AttrPort.Int(resolved.address.Port),
	}
}

func recordRequestMetric(ctx context.Context, operation, outcome, reason string) {
	portGatewayMetrics.Get().requests.Add(ctx, 1, metric.WithAttributes(
		telemetry.AttrOperation.String(operation),
		telemetry.AttrOutcome.String(outcome),
		telemetry.AttrReason.String(reason),
	))
}

func recordWakeMetric(ctx context.Context, duration time.Duration, outcome string) {
	telemetry.RecordWait(ctx, portGatewayMetrics.Get().wakeDuration, duration, metric.WithAttributes(
		telemetry.AttrOutcome.String(outcome),
	))
}

func recordWakeStageMetric(ctx context.Context, stage string, duration time.Duration, outcome string) {
	telemetry.RecordWait(ctx, portGatewayMetrics.Get().wakeStageDuration, duration, metric.WithAttributes(
		telemetry.AttrStage.String(stage),
		telemetry.AttrOutcome.String(outcome),
	))
}

func recordWakeAttemptMetric(ctx context.Context, outcome string) {
	portGatewayMetrics.Get().wakeAttempts.Add(ctx, 1, metric.WithAttributes(
		telemetry.AttrOutcome.String(outcome),
	))
}
