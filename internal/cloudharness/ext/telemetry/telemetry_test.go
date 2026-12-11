package telemetry

import (
	"context"
	"testing"
)

func TestTraceContextPropagation(t *testing.T) {
	if _, ok := TraceContextFromContext(nil); ok {
		t.Fatal("expected missing trace context for nil ctx")
	}
	tc := TraceContext{
		TraceID:      "4bf92f3577b34da6a3ce929d0e0e4736",
		SpanID:       "00f067aa0ba902b7",
		ParentSpanID: "11f067aa0ba902b7",
		TraceState:   "vendor=1",
		Sampled:      true,
	}
	ctx := WithTraceContext(context.Background(), tc)
	got, ok := TraceContextFromContext(ctx)
	if !ok || got != tc {
		t.Fatalf("TraceContextFromContext() = %+v, %v", got, ok)
	}
}
