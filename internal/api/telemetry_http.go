package api

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
	"github.com/superduck-ai/open-managed-agents/internal/telemetry"
)

const (
	clientClosedRequestStatus = 499
	slowRequestLogThreshold   = 2 * time.Second
)

var httpRequestDuration = telemetry.NewInstruments(func(meter metric.Meter) metric.Float64Histogram {
	return telemetry.Histogram(meter, "http.server.request.duration", "s", "HTTP server request duration", telemetry.LatencyBuckets())
})

type routeParam struct {
	logKey string
	attr   attribute.Key
}

var routeParams = map[string]routeParam{
	"session_id":      {logKey: "session_id", attr: telemetry.AttrSessionID},
	"sessionId":       {logKey: "session_id", attr: telemetry.AttrSessionID},
	"code_session_id": {logKey: "code_session_id", attr: telemetry.AttrCodeSessionID},
	"thread_id":       {attr: telemetry.AttrThreadID},
}

type requestTelemetry struct {
	traced   bool
	measured bool
	longPoll bool
}

var (
	tracedRequest     = requestTelemetry{traced: true, measured: true}
	measuredRequest   = requestTelemetry{measured: true}
	unobservedRequest = requestTelemetry{}
	longPollRequest   = requestTelemetry{longPoll: true}
)

var routeTelemetry = map[string]requestTelemetry{
	"/healthz":                                                  unobservedRequest,
	"/readyz":                                                   unobservedRequest,
	"/connector/*":                                              unobservedRequest,
	"/v1/filestore/fs/listDirectory":                            unobservedRequest,
	"/v1/filestore/fs/readFile":                                 unobservedRequest,
	"/v1/filestore/fs/readMetadata":                             unobservedRequest,
	"/v1/filestore/fs/makeDirectory":                            unobservedRequest,
	"/v1/filestore/fs/removeDirectory":                          unobservedRequest,
	"/v1/filestore/fs/copyFile":                                 unobservedRequest,
	"/v1/filestore/fs/moveDirectory":                            unobservedRequest,
	"/v1/sessions/{session_id}/events/stream":                   unobservedRequest,
	"/v1/sessions/{session_id}/threads/{thread_id}/stream":      unobservedRequest,
	"/web-api/sessions/{sessionId}/stream":                      unobservedRequest,
	"/v1/code/upstreamproxy/ws":                                 unobservedRequest,
	"/v1/code/sessions/{code_session_id}/worker/events/stream":  unobservedRequest,
	"/v1/code/sessions/{code_session_id}/worker/otlp/v1/logs":   unobservedRequest,
	"/v1/code/sessions/{code_session_id}/worker/otlp/v1/traces": unobservedRequest,
	"/v1/code/sessions/{code_session_id}/worker/heartbeat":      measuredRequest,
	"/v1/code/brain/claims":                                     longPollRequest,
}

func eachRouteParam(r *http.Request, visit func(routeParam, string)) {
	routeContext := chi.RouteContext(r.Context())
	if routeContext == nil {
		return
	}
	for index, key := range routeContext.URLParams.Keys {
		if param, ok := routeParams[key]; ok && index < len(routeContext.URLParams.Values) {
			visit(param, routeContext.URLParams.Values[index])
		}
	}
}

func routeParamLogAttrs(r *http.Request) []any {
	var attrs []any
	eachRouteParam(r, func(param routeParam, value string) {
		if param.logKey != "" {
			attrs = append(attrs, param.logKey, value)
		}
	})
	return attrs
}

func observeRequests(logger *slog.Logger, routes chi.Routes) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			matchedRoute, policy := matchRequestTelemetry(routes, r)
			startedAt := time.Now()
			requestID := httpapi.RequestID(r.Context())
			ctx, span := r.Context(), trace.SpanFromContext(r.Context())
			if policy.traced {
				ctx, span = telemetry.StartRoot(ctx, r.Method, workerTraceParent(r),
					attribute.String("http.request.method", r.Method),
					telemetry.AttrRequestID.String(requestID),
				)
				r = r.WithContext(ctx)
			}
			requestLogged := logger.Enabled(ctx, slog.LevelDebug)
			var fields logRequestFields
			if requestLogged {
				fields = requestLogFields(r)
				logger.DebugContext(ctx, "http request", httpLogAttrs("request", requestID, fields)...)
			}

			wrapped := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
			next.ServeHTTP(wrapped, r)
			elapsed := time.Since(startedAt)
			status, canceled := wrapped.Status(), false
			if status == 0 {
				status = http.StatusOK
			}
			if status >= http.StatusInternalServerError && httpapi.ClientGone(r) {
				status, canceled = clientClosedRequestStatus, true
			}
			route := requestRoutePattern(r, matchedRoute)
			if policy.traced {
				endRequestSpan(span, r, route, status, canceled)
			}
			if policy.measured {
				httpRequestDuration.Get().Record(ctx, elapsed.Seconds(), metric.WithAttributes(
					attribute.String("http.request.method", r.Method),
					attribute.String("http.route", route),
					attribute.Int("http.response.status_code", status),
				))
			}
			level := responseLogLevel(status, canceled, elapsed, policy.longPoll)
			if !logger.Enabled(ctx, level) {
				return
			}
			if !requestLogged {
				fields = requestLogFields(r)
			}
			attrs := httpLogAttrs("response", requestID, fields, "status", status, "duration_ms", durationMilliseconds(elapsed))
			logger.Log(ctx, level, "http response", append(attrs, routeParamLogAttrs(r)...)...)
		})
	}
}

func endRequestSpan(span trace.Span, r *http.Request, route string, status int, canceled bool) {
	if canceled {
		span.SetAttributes(attribute.Bool("oma.client_canceled", true))
	}
	span.SetName(r.Method + " " + route)
	span.SetAttributes(attribute.String("http.route", route), attribute.Int("http.response.status_code", status))
	eachRouteParam(r, func(param routeParam, value string) {
		span.SetAttributes(param.attr.String(value))
	})
	if status >= http.StatusInternalServerError {
		span.SetStatus(codes.Error, http.StatusText(status))
	}
	span.End()
}

func workerTraceParent(r *http.Request) string {
	path := r.URL.Path
	if path == "/v1/messages" || path == "/v1/chat/completions" || path == "/v1/responses" || strings.HasPrefix(path, "/v1/code/") || strings.HasPrefix(path, "/v2/ccr-sessions/") || strings.HasPrefix(path, "/v2/sessions/") {
		return r.Header.Get(telemetry.TraceParentHeader)
	}
	return ""
}

func matchRequestTelemetry(routes chi.Routes, r *http.Request) (string, requestTelemetry) {
	if routes == nil {
		return "", tracedRequest
	}
	matched := routes.Find(chi.NewRouteContext(), r.Method, r.URL.Path)
	if policy, ok := routeTelemetry[matched]; ok {
		return matched, policy
	}
	if matched == "" && strings.HasPrefix(r.URL.Path, "/v1/filestore/fs/") {
		return matched, unobservedRequest
	}
	return matched, tracedRequest
}

func requestTelemetryFor(routes chi.Routes, r *http.Request) requestTelemetry {
	_, policy := matchRequestTelemetry(routes, r)
	return policy
}

func requestRoutePattern(r *http.Request, matchedRoute string) string {
	if routeContext := chi.RouteContext(r.Context()); routeContext != nil {
		if pattern := routeContext.RoutePattern(); pattern != "" {
			if strings.HasSuffix(pattern, "/*") && matchedRoute != "" && !strings.HasSuffix(matchedRoute, "/*") {
				return matchedRoute
			}
			return pattern
		}
	}
	if matchedRoute != "" {
		return matchedRoute
	}
	return "unmatched"
}

func annotatePrincipalSpan(ctx context.Context, principal auth.Principal) {
	span := trace.SpanFromContext(ctx)
	span.SetAttributes(
		telemetry.AttrOrganizationUUID.String(principal.OrganizationUUID),
		telemetry.AttrWorkspaceUUID.String(principal.WorkspaceUUID),
	)
	if principal.CodeSessionExternalID != "" {
		span.SetAttributes(
			telemetry.AttrCodeSessionID.String(principal.CodeSessionExternalID),
			telemetry.AttrSessionID.String(principal.PublicSessionExternalID),
		)
	}
}
