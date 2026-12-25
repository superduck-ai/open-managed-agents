package porttunnel

import (
	"context"

	"go.opentelemetry.io/otel/metric"

	"github.com/superduck-ai/open-managed-agents/internal/telemetry"
)

type tunnelInstruments struct {
	active metric.Int64UpDownCounter
	events metric.Int64Counter
}

var portTunnelMetrics = telemetry.NewInstruments(func(meter metric.Meter) tunnelInstruments {
	return tunnelInstruments{
		active: telemetry.UpDownCounter(meter, "oma.session_port.tunnels.active", "{tunnel}", "Active session port tunnel connections"),
		events: telemetry.Counter(meter, "oma.session_port.tunnel.events", "{event}", "Session port tunnel lifecycle events"),
	}
})

func recordTunnelConnected(ctx context.Context, replaced bool) {
	instruments := portTunnelMetrics.Get()
	if !replaced {
		instruments.active.Add(ctx, 1)
	}
	instruments.events.Add(ctx, 1, metric.WithAttributes(
		telemetry.AttrEventType.String("connected"),
	))
}

func recordTunnelDisconnected(ctx context.Context, reason string, removed bool) {
	instruments := portTunnelMetrics.Get()
	if removed {
		instruments.active.Add(ctx, -1)
	}
	instruments.events.Add(ctx, 1, metric.WithAttributes(
		telemetry.AttrEventType.String("disconnected"),
		telemetry.AttrReason.String(reason),
	))
}
