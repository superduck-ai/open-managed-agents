package platformapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
)

func TestPreviewProviderModelsRejectsSSRFByDefault(t *testing.T) {
	t.Parallel()

	var hits atomic.Int32
	internalTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"secret-internal-model"}]}`))
	}))
	defer internalTarget.Close()

	discovery := providerModelDiscovery{
		client: llmproviders.NewHTTPClient(2 * time.Second),
	}
	req := httptest.NewRequest(
		http.MethodPost,
		"/api/console/organizations/org/llm_providers/preview_models",
		strings.NewReader(`{"api_backend":"messages","base_url":"`+internalTarget.URL+`","api_key":"sk-test"}`),
	)
	rec := httptest.NewRecorder()
	discovery.previewProviderModels(rec, req)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (body=%s)", rec.Code, rec.Body.String())
	}
	if hits.Load() != 0 {
		t.Fatalf("internal loopback server received %d requests, want 0", hits.Load())
	}

	allowInsecureDiscovery := providerModelDiscovery{
		client: llmproviders.NewHTTPClientWithConfig(2*time.Second, config.LLMProvidersConfig{AllowInsecure: true}),
	}
	allowedReq := httptest.NewRequest(
		http.MethodPost,
		"/api/console/organizations/org/llm_providers/preview_models",
		strings.NewReader(`{"api_backend":"messages","base_url":"`+internalTarget.URL+`","api_key":"sk-test"}`),
	)
	allowedRec := httptest.NewRecorder()
	allowInsecureDiscovery.previewProviderModels(allowedRec, allowedReq)
	if allowedRec.Code != http.StatusOK || hits.Load() != 1 {
		t.Fatalf("allow_insecure status = %d hits = %d, want 200 and 1 hit (body=%s)", allowedRec.Code, hits.Load(), allowedRec.Body.String())
	}
}
