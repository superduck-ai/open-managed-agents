package sessions

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/config"
)

func TestSessionThreadRoutesAcceptRequestsWithoutManagedBeta(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := NewHandler(config.Config{}, nil, &codesessions.Service{}, nil, nil, nil, logger)
	routes := []struct{ method, path string }{
		{http.MethodGet, "/sesn_contract/threads"},
		{http.MethodGet, "/sesn_contract/threads/sthr_contract"},
		{http.MethodPost, "/sesn_contract/threads/sthr_contract/archive"},
		{http.MethodGet, "/sesn_contract/threads/sthr_contract/events"},
		{http.MethodGet, "/sesn_contract/threads/sthr_contract/stream"},
	}
	variants := []struct {
		name  string
		query string
		beta  string
	}{
		{name: "no_beta"},
		{name: "query_only", query: "?beta=true"},
		{name: "other_beta", beta: "other-beta"},
		{name: "managed_beta", beta: "managed-agents-2026-04-01"},
		{name: "managed_beta_with_query", query: "?beta=true", beta: "managed-agents-2026-04-01"},
	}
	for _, route := range routes {
		for _, variant := range variants {
			t.Run(route.method+route.path+"/"+variant.name, func(t *testing.T) {
				request := httptest.NewRequest(route.method, route.path+variant.query, nil)
				if variant.beta != "" {
					request.Header.Set("anthropic-beta", variant.beta)
				}
				response := httptest.NewRecorder()
				h.ServeHTTP(response, request)
				if response.Code != http.StatusUnauthorized {
					t.Fatalf("status=%d want 401 resource authentication: %s", response.Code, response.Body.String())
				}
			})
		}
	}
}
