package agentspans

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/telemetryexport"
)

type fakeDestinationStore struct {
	destinations []db.TelemetryDestination
}

func (f fakeDestinationStore) ListTelemetryDestinationsForWorkspace(context.Context, string, string) ([]db.TelemetryDestination, error) {
	return f.destinations, nil
}

type fakeDeliveryPublisher struct {
	mu         sync.Mutex
	deliveries []telemetryexport.Delivery
}

func (f *fakeDeliveryPublisher) Publish(_ context.Context, delivery telemetryexport.Delivery) error {
	f.mu.Lock()
	f.deliveries = append(f.deliveries, delivery)
	f.mu.Unlock()
	return nil
}

func TestSinkFlushesToOpenObserveAndCustomerExporter(t *testing.T) {
	var (
		mu        sync.Mutex
		gotPath   string
		gotStream string
		gotAuth   string
		gotSpans  int
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var decoded coltracepb.ExportTraceServiceRequest
		_ = proto.Unmarshal(body, &decoded)
		mu.Lock()
		gotPath = r.URL.Path
		gotStream = r.Header.Get("stream-name")
		gotAuth = r.Header.Get("Authorization")
		for _, rs := range decoded.ResourceSpans {
			for _, ss := range rs.ScopeSpans {
				gotSpans += len(ss.Spans)
			}
		}
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	publisher := &fakeDeliveryPublisher{}
	exporter := telemetryexport.NewExporter(fakeDestinationStore{
		destinations: []db.TelemetryDestination{{
			UUID:                  "dest-1",
			TracesContentMode:     "metadata_only",
			TracesMaxContentBytes: DefaultMaxContentBytes,
		}},
	}, publisher)

	cfg := config.ObservabilityConfig{
		Enabled:               true,
		ContentCaptureEnabled: true,
		Backend:               config.ObservabilityBackendOpenObserve,
		OpenObserve: config.OpenObserveConfig{
			BaseURL:      server.URL,
			Organization: "oma",
			SpansStream:  "oma_agent_spans",
			Ingestion:    config.BackendCredentialsConfig{Username: "ingest", Password: "secret"},
		},
	}
	var resolvedWorkspace bool
	sink := NewSink(cfg, exporter, func(context.Context, string, string) (string, error) {
		resolvedWorkspace = true
		return "wrkspc_resolved", nil
	}, nil)
	if sink == nil {
		t.Fatal("NewSink() returned nil")
	}

	now := time.Now().UTC()
	sink.Emit(Record{
		Scope: Scope{
			OrganizationUUID: "org-1",
			WorkspaceUUID:    "ws-1",
			SessionID:        "sesn_1",
			CodeSessionID:    "cse_1",
			PrimaryThreadID:  "sthr_1",
			ThreadID:         "sthr_1",
			SegmentID:        "cse_1",
			AgentID:          "agent_1",
			AgentVersion:     1,
		},
		Span: Span{
			Kind:           KindToolUse,
			TraceID:        "4bf92f3577b34da6a3ce929d0e0e4736",
			SpanID:         "00f067aa0ba902b7",
			Name:           "oma.tool_use Bash",
			Start:          now.Add(-time.Second),
			End:            now,
			Status:         StatusOK,
			Sampled:        true,
			ExportCustomer: true,
			ToolName:       "Bash",
			ToolRawName:    "Bash",
			ToolCallID:     "toolu_1",
			ToolResultText: "ok",
		},
	})
	sink.Close(context.Background())

	mu.Lock()
	defer mu.Unlock()
	if gotPath != "/api/oma/v1/traces" || gotStream != "oma_agent_spans" || gotAuth == "" || gotSpans != 1 {
		t.Fatalf("OpenObserve request = (%q, %q, auth=%v, spans=%d)", gotPath, gotStream, gotAuth != "", gotSpans)
	}
	publisher.mu.Lock()
	defer publisher.mu.Unlock()
	if !resolvedWorkspace || len(publisher.deliveries) != 1 {
		t.Fatalf("customer export resolved=%v deliveries=%d", resolvedWorkspace, len(publisher.deliveries))
	}
}

func TestNilSinkIsSafe(t *testing.T) {
	var sink *Sink
	sink.Emit(Record{})
	sink.Close(context.Background())
}
