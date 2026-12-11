package tracecontext

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParseRejectsInvalidTraceParents(t *testing.T) {
	for _, value := range []string{
		"",
		"00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7",
		"00-00000000000000000000000000000000-00f067aa0ba902b7-01",
		"00-4bf92f3577b34da6a3ce929d0e0e4736-0000000000000000-01",
		"ff-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
		"00-4BF92F3577B34DA6A3CE929D0E0E4736-00f067aa0ba902b7-01",
		"00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01-extra",
		"0-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
	} {
		if _, ok := Parse(value, ""); ok {
			t.Fatalf("accepted %q", value)
		}
	}
}

func TestParseKeepsValidContexts(t *testing.T) {
	parsed, ok := Parse(" 00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-00 ", " vendor=a ")
	if !ok || parsed.TraceParent != "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-00" || parsed.TraceState != "vendor=a" {
		t.Fatalf("parsed = %+v %v", parsed, ok)
	}
	future, ok := Parse("01-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01-future", strings.Repeat("x", 513))
	if !ok || future.TraceParent != "01-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01" || future.TraceState != "" {
		t.Fatalf("future version = %+v %v", future, ok)
	}
	if parsed, _ := Parse("00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01", "bad\nstate"); parsed.TraceState != "" {
		t.Fatal("accepted control characters in tracestate")
	}
}

func TestFromRequestRequiresOneTraceParent(t *testing.T) {
	request := httptest.NewRequest("POST", "/", nil)
	if _, ok := FromRequest(request); ok {
		t.Fatal("accepted missing header")
	}
	request.Header.Add("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	request.Header.Add("tracestate", "a=1")
	request.Header.Add("tracestate", "b=2")
	parsed, ok := FromRequest(request)
	if !ok || parsed.TraceState != "a=1,b=2" {
		t.Fatalf("parsed = %+v", parsed)
	}
	request.Header.Add("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b8-01")
	if _, ok := FromRequest(request); ok {
		t.Fatal("accepted duplicate traceparent")
	}
}

func TestPartsFormatAndIDs(t *testing.T) {
	parts, ok := ParseParts("00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01", "vendor=1")
	if !ok || parts.TraceID != "4bf92f3577b34da6a3ce929d0e0e4736" || parts.SpanID != "00f067aa0ba902b7" || !parts.Sampled || parts.TraceState != "vendor=1" {
		t.Fatalf("ParseParts() = %+v, %v", parts, ok)
	}
	unsampled, ok := ParseParts("00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-00", "")
	if !ok || unsampled.Sampled {
		t.Fatalf("ParseParts(unsampled) = %+v, %v", unsampled, ok)
	}
	if got := Format(parts.TraceID, parts.SpanID, true); got != "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01" {
		t.Fatalf("Format(true) = %q", got)
	}
	if got := Format(parts.TraceID, parts.SpanID, false); got != "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-00" {
		t.Fatalf("Format(false) = %q", got)
	}
	if traceID := NewTraceID(); len(traceID) != 32 || strings.Trim(traceID, "0") == "" {
		t.Fatalf("NewTraceID() = %q", traceID)
	}
	if spanID := NewSpanID(); len(spanID) != 16 || strings.Trim(spanID, "0") == "" {
		t.Fatalf("NewSpanID() = %q", spanID)
	}
	if spanID := SpanIDFromUUID("4bf92f35-77b3-4da6-a3ce-929d0e0e4736"); spanID != "4bf92f3577b34da6" {
		t.Fatalf("SpanIDFromUUID() = %q", spanID)
	}
	if spanID := SpanIDFromUUID("00000000-0000-0000-0000-000000000001"); len(spanID) != 16 || strings.Trim(spanID, "0") == "" {
		t.Fatalf("SpanIDFromUUID(zero-prefix) = %q", spanID)
	}
}
