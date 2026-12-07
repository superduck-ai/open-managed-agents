package mcpworker

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/sessioncontract"
)

func TestWorkerProxyHeadersAndProgressDelta(t *testing.T) {
	var sawToken, sawCallID, sawThread, sawQuery string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawToken = r.Header.Get("Authorization")
		sawCallID = r.Header.Get(sessioncontract.HeaderHarnessMCPCallID)
		sawThread = r.Header.Get(headerRuntimeThread)
		sawQuery = r.URL.Query().Get("mcp_url")
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var rpc struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Meta struct {
					ProgressToken any `json:"progressToken"`
				} `json:"_meta"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&rpc)
		switch rpc.Method {
		case "initialize":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Mcp-Session-Id", "sid-1")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      rpc.ID,
				"result": map[string]any{
					"protocolVersion": "2025-11-25",
					"capabilities":    map[string]any{"tools": map[string]any{}},
					"serverInfo":      map[string]string{"name": "demo", "version": "1.0.0"},
				},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/call":
			w.Header().Set("Content-Type", "text/event-stream")
			flusher := w.(http.Flusher)
			prog, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"method":  "notifications/progress",
				"params":  map[string]any{"progressToken": rpc.Params.Meta.ProgressToken, "progress": 1},
			})
			_, _ = io.WriteString(w, "data: "+string(prog)+"\n\n")
			flusher.Flush()
			_, _ = io.WriteString(w, "data: {\"jsonrpc\":\"2.0\",\"id\":"+string(rpc.ID)+",\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"ok\"}]}}\n\n")
			flusher.Flush()
		}
	}))
	defer proxy.Close()

	w := New(nil, nil, Options{
		APIURL:      proxy.URL,
		WorkerToken: "tok-worker",
		HTTPClient:  proxy.Client(),
	})
	var deltas atomic.Int32
	outcome := w.callThroughProxy(t.Context(), db.HarnessToolExecution{
		CodeSessionExternalID: "cs_1",
		ThreadExternalID:      "thr_1",
		ToolUUID:              "00000000-0000-0000-0000-000000000009",
	}, codesessions.HarnessMCPExecutionTarget{
		ServerName:     "demo",
		ServerURL:      "https://mcp.demo.example/v1",
		RemoteToolName: "ping",
		Arguments:      json.RawMessage(`{}`),
	}, func([]byte) {
		deltas.Add(1)
	})
	if outcome.State != db.HarnessMCPCallStateSucceeded {
		t.Fatalf("outcome = %+v, want succeeded", outcome)
	}
	if sawToken != "Bearer tok-worker" || sawCallID != "00000000-0000-0000-0000-000000000009" || sawThread != "thr_1" || sawQuery != "https://mcp.demo.example/v1" {
		t.Fatalf("unexpected proxy headers/query: token=%q call=%q thread=%q query=%q", sawToken, sawCallID, sawThread, sawQuery)
	}
	if deltas.Load() != 1 {
		t.Fatalf("deltas = %d, want 1", deltas.Load())
	}
}

func TestWorkerCancelInactiveCalls(t *testing.T) {
	w := New(nil, nil, Options{})
	ctx1, cancel1 := context.WithCancel(t.Context())
	ctx2, cancel2 := context.WithCancel(t.Context())
	defer cancel1()
	defer cancel2()

	w.inFlight["call-1"] = cancel1
	w.inFlight["call-2"] = cancel2
	w.cancelInactiveCalls([]string{"call-1", "call-2"}, map[string]struct{}{"call-1": {}})

	if ctx1.Err() != nil {
		t.Fatal("active call-1 should not be cancelled")
	}
	if ctx2.Err() == nil {
		t.Fatal("inactive call-2 should be cancelled")
	}
}
