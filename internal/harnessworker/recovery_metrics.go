package harnessworker

import (
	"context"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/internal/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

type deliveryMetrics struct {
	redeliveries metric.Int64Counter
	ackAge       metric.Float64Histogram
}

var recoveryMetrics = telemetry.NewInstruments(func(m metric.Meter) deliveryMetrics {
	return deliveryMetrics{
		redeliveries: telemetry.Counter(m, "oma.harness.redeliveries", "{message}", "Redelivered global messages entering execution"),
		ackAge:       telemetry.Histogram(m, "oma.harness.redelivery.ack_age", "s", "Time from original publication to confirmed acknowledgment of redelivered global messages", []float64{.01, .025, .05, .1, .25, .5, 1, 2, 5, 10, 14, 15, 16, 20, 25, 30, 31, 45, 60, 120, 300, 600}),
	}
})

type observedRedelivery struct {
	jetstream.Msg
	published time.Time
	now       func() time.Time
	attrs     metric.MeasurementOption
}

func observeDelivery(ctx context.Context, msg jetstream.Msg, resume bool, now func() time.Time) jetstream.Msg {
	meta, err := msg.Metadata()
	if err != nil || meta.NumDelivered < 2 {
		return msg
	}
	queue, attempt := "turn", "2"
	if resume {
		queue = "resume"
	}
	if meta.NumDelivered > 2 {
		attempt = "3+"
	}
	attrs := metric.WithAttributes(attribute.String("oma.harness.queue", queue), attribute.String("oma.harness.attempt", attempt))
	recoveryMetrics.Get().redeliveries.Add(ctx, 1, attrs)
	return observedRedelivery{Msg: msg, published: meta.Timestamp, now: now, attrs: attrs}
}

func (m observedRedelivery) DoubleAck(ctx context.Context) error {
	err := m.Msg.DoubleAck(ctx)
	if err == nil && !m.published.IsZero() {
		telemetry.RecordWait(ctx, recoveryMetrics.Get().ackAge, m.now().Sub(m.published), m.attrs)
	}
	return err
}
