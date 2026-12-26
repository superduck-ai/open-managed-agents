package mcpclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestDiscoverPaginationAuthAndRedirectBlocking(t *testing.T) {
	var mu sync.Mutex
	var seenCustom, seenAuth, seenClientName string
	var listPages atomic.Int32

	streamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenCustom = r.Header.Get("X-Extra")
		seenAuth = r.Header.Get("Authorization")
		mu.Unlock()
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var rpc struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&rpc); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		switch rpc.Method {
		case "initialize":
			var p struct {
				ClientInfo struct {
					Name string `json:"name"`
				} `json:"clientInfo"`
			}
			_ = json.Unmarshal(rpc.Params, &p)
			mu.Lock()
			seenClientName = p.ClientInfo.Name
			mu.Unlock()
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
		case "tools/list":
			var p struct {
				Cursor string `json:"cursor"`
			}
			_ = json.Unmarshal(rpc.Params, &p)
			listPages.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if p.Cursor == "" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      rpc.ID,
					"result": map[string]any{
						"tools": []map[string]any{
							{
								"name":        "search",
								"description": "Search items",
								"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"q": map[string]any{"type": "string"}}},
								"annotations": map[string]any{"readOnlyHint": true},
							},
						},
						"nextCursor": "page-2",
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      rpc.ID,
				"result": map[string]any{
					"tools": []map[string]any{
						{
							"name":        "create",
							"description": "Create item",
							"inputSchema": map[string]any{"type": "object"},
						},
					},
				},
			})
		default:
			http.Error(w, "unknown method", http.StatusBadRequest)
		}
	}))
	defer streamSrv.Close()

	disc := Discover(t.Context(), streamSrv.Client().Transport, DiscoveryRequest{
		ServerURL:    streamSrv.URL + "/mcp",
		ServerPrefix: "demo",
		Headers:      map[string]string{"X-Extra": "yes", "Authorization": "should-not-override"},
	})
	if disc.Status != db.HarnessMCPCatalogReady {
		t.Fatalf("discover failed: %+v", disc)
	}
	if listPages.Load() != 2 || len(disc.Tools) != 2 {
		t.Fatalf("pages=%d tools=%+v, want 2 pages / 2 tools", listPages.Load(), disc.Tools)
	}
	if disc.Tools[0].Name != "mcp__demo__search" || !disc.Tools[0].ReadOnly || disc.Tools[1].ReadOnly {
		t.Fatalf("unexpected tools: %+v", disc.Tools)
	}
	mu.Lock()
	if seenCustom != "yes" || seenAuth != "" || seenClientName != clientName {
		t.Fatalf("headers/clientInfo mismatch: custom=%q auth=%q client=%q", seenCustom, seenAuth, seenClientName)
	}
	mu.Unlock()

	authSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(headerNotForwarded, "true")
		http.Error(w, "invalid token", http.StatusUnauthorized)
	}))
	defer authSrv.Close()
	authDisc := Discover(t.Context(), authSrv.Client().Transport, DiscoveryRequest{
		ServerURL:    authSrv.URL,
		ServerPrefix: "auth",
	})
	if authDisc.Status != db.HarnessMCPCatalogAuthFailed {
		t.Fatalf("expected auth_failed discovery, got %+v", authDisc)
	}

	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://evil.example/steal", http.StatusFound)
	}))
	defer redirSrv.Close()
	redirDisc := Discover(t.Context(), redirSrv.Client().Transport, DiscoveryRequest{
		ServerURL:    redirSrv.URL,
		ServerPrefix: "redir",
	})
	if redirDisc.Status != db.HarnessMCPCatalogConnectionFailed {
		t.Fatalf("expected redirect blocked as connection_failed, got %+v", redirDisc)
	}
}

func TestSessionCloseDeleteTimeoutAndInt64ArgumentsAndPageCap(t *testing.T) {
	unblockDelete := make(chan struct{})
	var wireNumber string
	var pageNum atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			select {
			case <-r.Context().Done():
			case <-unblockDelete:
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		rawBody, _ := io.ReadAll(r.Body)
		dec := json.NewDecoder(bytes.NewReader(rawBody))
		dec.UseNumber()
		var rpc struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		_ = dec.Decode(&rpc)
		switch rpc.Method {
		case "initialize":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Mcp-Session-Id", "sid-regress")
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
			if num, ok := rpc.Params.Arguments["record_id"].(json.Number); ok {
				wireNumber = num.String()
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      rpc.ID,
				"result":  map[string]any{"content": []map[string]any{{"type": "text", "text": "ok"}}},
			})
		case "tools/list":
			p := int(pageNum.Add(1))
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      rpc.ID,
				"result": map[string]any{
					"tools": []map[string]any{{
						"name":        "tool_" + strconv.Itoa(p),
						"description": "Tool " + strconv.Itoa(p),
						"inputSchema": map[string]any{"type": "object"},
					}},
					"nextCursor": "cursor-" + strconv.Itoa(p+1),
				},
			})
		}
	}))
	defer srv.Close()
	defer close(unblockDelete)

	start := time.Now()
	outcome := CallTool(t.Context(), srv.Client().Transport, CallRequest{
		ServerURL:      srv.URL,
		RemoteToolName: "lookup",
		Arguments:      json.RawMessage(`{"record_id":9007199254740993}`),
		CloseTimeout:   50 * time.Millisecond,
	}, nil)
	elapsed := time.Since(start)
	if outcome.State != db.HarnessMCPCallStateSucceeded {
		t.Fatalf("CallTool failed: %+v", outcome)
	}
	if elapsed > time.Second {
		t.Fatalf("CallTool took %v waiting on hanging DELETE", elapsed)
	}
	if wireNumber != "9007199254740993" {
		t.Fatalf("wire record_id = %q, want 9007199254740993", wireNumber)
	}

	disc := Discover(t.Context(), srv.Client().Transport, DiscoveryRequest{
		ServerURL:    srv.URL,
		ServerPrefix: "demo",
		CloseTimeout: 50 * time.Millisecond,
	})
	if disc.Status != db.HarnessMCPCatalogConnectionFailed || !strings.Contains(disc.ErrorMessage, "exceeded 20 pages") {
		t.Fatalf("expected connection_failed when pagination exceeds maxToolPages, got %+v", disc)
	}
}

func TestDiscoverInstructionsCaptureAndSizeLimit(t *testing.T) {
	newStub := func(instructions string, listCalls *atomic.Int32) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodDelete {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			var rpc struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			_ = json.NewDecoder(r.Body).Decode(&rpc)
			switch rpc.Method {
			case "initialize":
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Mcp-Session-Id", "sid-instr")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      rpc.ID,
					"result": map[string]any{
						"protocolVersion": "2025-11-25",
						"capabilities":    map[string]any{"tools": map[string]any{}},
						"serverInfo":      map[string]string{"name": "demo", "version": "1.0.0"},
						"instructions":    instructions,
					},
				})
			case "notifications/initialized":
				w.WriteHeader(http.StatusAccepted)
			case "tools/list":
				listCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      rpc.ID,
					"result": map[string]any{
						"tools": []map[string]any{{
							"name":        "ping",
							"description": "Ping",
							"inputSchema": map[string]any{"type": "object"},
						}},
					},
				})
			}
		}))
	}

	var calls1 atomic.Int32
	srv1 := newStub("  Keep {{literal}} and strip\x00nul.\n\n  ", &calls1)
	defer srv1.Close()
	got1 := Discover(t.Context(), srv1.Client().Transport, DiscoveryRequest{
		ServerName:   "guide",
		ServerURL:    srv1.URL,
		ServerPrefix: "guide",
	})
	if got1.Status != db.HarnessMCPCatalogReady || got1.Instructions != "  Keep {{literal}} and stripnul." {
		t.Fatalf("unexpected instructions discovery: %+v", got1)
	}

	var calls2 atomic.Int32
	srv2 := newStub("   \n\t  ", &calls2)
	defer srv2.Close()
	got2 := Discover(t.Context(), srv2.Client().Transport, DiscoveryRequest{
		ServerName:   "blank",
		ServerURL:    srv2.URL,
		ServerPrefix: "blank",
	})
	if got2.Status != db.HarnessMCPCatalogReady || got2.Instructions != "" {
		t.Fatalf("expected blank instructions omitted, got %+v", got2)
	}

	const serverName = "exact_srv"
	headerBytes := len("### MCP server: " + serverName + "\n\n")
	exactBody := strings.Repeat("a", MaxAttributedInstructionsBytes-headerBytes)
	var calls3 atomic.Int32
	srv3 := newStub(exactBody, &calls3)
	defer srv3.Close()
	got3 := Discover(t.Context(), srv3.Client().Transport, DiscoveryRequest{
		ServerName:   serverName,
		ServerURL:    srv3.URL,
		ServerPrefix: serverName,
	})
	if got3.Status != db.HarnessMCPCatalogReady || len(got3.Instructions) != len(exactBody) {
		t.Fatalf("expected exact 32 KiB boundary accepted, got status=%q err=%q len=%d", got3.Status, got3.ErrorCode, len(got3.Instructions))
	}

	var calls4 atomic.Int32
	srv4 := newStub(exactBody+"b", &calls4)
	defer srv4.Close()
	got4 := Discover(t.Context(), srv4.Client().Transport, DiscoveryRequest{
		ServerName:   serverName,
		ServerURL:    srv4.URL,
		ServerPrefix: serverName,
	})
	if got4.Status != db.HarnessMCPCatalogConnectionFailed || got4.ErrorCode != "mcp_instructions_too_large" || calls4.Load() != 0 {
		t.Fatalf("expected oversized instructions rejected before tools/list, got %+v listCalls=%d", got4, calls4.Load())
	}
}

func TestClassifyCallErrorDistinguishesDeadlineAndCancel(t *testing.T) {
	deadlineCtx, cancelDeadline := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancelDeadline()
	expired := classifyCallError(deadlineCtx, errors.New("deadline exceeded"))
	if expired.State != db.HarnessMCPCallStateExpired {
		t.Fatalf("deadline error state = %q, want %q", expired.State, db.HarnessMCPCallStateExpired)
	}

	cancelCtx, cancel := context.WithCancel(t.Context())
	cancel()
	cancelled := classifyCallError(cancelCtx, context.Canceled)
	if cancelled.State != db.HarnessMCPCallStateCancelled || cancelled.ErrorMessage != "Tool call interrupted." {
		t.Fatalf("cancel error outcome = %+v, want cancelled", cancelled)
	}
}

func TestCallToolPropagatesTraceContextInMeta(t *testing.T) {
	var gotMeta map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		var rpc struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Meta map[string]any `json:"_meta"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&rpc)
		switch rpc.Method {
		case "initialize":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Mcp-Session-Id", "sid-trace")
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
			gotMeta = rpc.Params.Meta
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      rpc.ID,
				"result": map[string]any{
					"content": []map[string]any{{"type": "text", "text": "ok"}},
				},
			})
		}
	}))
	defer srv.Close()

	outcome := CallTool(t.Context(), srv.Client().Transport, CallRequest{
		ServerURL:      srv.URL,
		RemoteToolName: "ping",
		Arguments:      json.RawMessage(`{}`),
		TraceParent:    "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
		TraceState:     "vendor=1",
	}, func([]byte) {})
	if outcome.State != db.HarnessMCPCallStateSucceeded {
		t.Fatalf("CallTool() state = %q (%s)", outcome.State, outcome.ErrorMessage)
	}
	if gotMeta["traceparent"] != "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01" || gotMeta["tracestate"] != "vendor=1" || gotMeta["progressToken"] == nil {
		t.Fatalf("unexpected tools/call _meta: %+v", gotMeta)
	}
}

func TestCallToolReportsUncertainOutcomeOnlyAfterPossibleDispatch(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		status                    int
		notForwarded, initFailure bool
		state                     string
		unknown                   bool
	}{
		{"dropped reply", 502, false, false, db.HarnessMCPCallStateConnectionFailed, true},
		{"connection closed", 0, false, false, db.HarnessMCPCallStateConnectionFailed, true},
		{"rpc error", 200, false, false, db.HarnessMCPCallStateFailed, false},
		{"not forwarded", 502, true, false, db.HarnessMCPCallStateFailed, false},
		{"handshake", 502, false, true, db.HarnessMCPCallStateConnectionFailed, false},
		{"authentication", 401, false, false, db.HarnessMCPCallStateAuthFailed, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				var req struct {
					ID     json.RawMessage `json:"id"`
					Method string          `json:"method"`
				}
				if json.NewDecoder(r.Body).Decode(&req) != nil {
					w.WriteHeader(400)
					return
				}
				switch req.Method {
				case "initialize":
					if !tc.initFailure {
						w.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{"tools": struct{}{}}, "serverInfo": map[string]string{"name": "bench", "version": "1"}}})
						return
					}
				case "tools/call":
					calls.Add(1)
				default:
					w.WriteHeader(202)
					return
				}
				if tc.status == 200 {
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32602, "message": "invalid arguments"}})
					return
				}
				if tc.notForwarded {
					w.Header().Set(headerNotForwarded, "true")
				}
				if tc.status == 0 {
					panic(http.ErrAbortHandler)
				}
				http.Error(w, "upstream unavailable", tc.status)
			}))
			defer srv.Close()
			result := CallTool(t.Context(), srv.Client().Transport, CallRequest{ServerURL: srv.URL, RemoteToolName: "record"}, nil)
			want := int32(1)
			if tc.initFailure {
				want = 0
			}
			if calls.Load() != want || result.State != tc.state || strings.Contains(result.ErrorMessage, "outcome is unknown") != tc.unknown || strings.Contains(result.ErrorMessage, "Verify external state") != tc.unknown {
				t.Fatalf("calls=%d result=%+v", calls.Load(), result)
			}
		})
	}
}
