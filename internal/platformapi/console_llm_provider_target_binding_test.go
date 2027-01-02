package platformapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/llmproviders"
)

func TestRequireAPIKeyForEndpointChange(t *testing.T) {
	t.Parallel()

	current := db.LLMProvider{
		BaseURL:    "https://api.example.com/v1",
		APIBackend: llmproviders.Messages,
	}

	cases := []struct {
		name        string
		nextBaseURL string
		nextBackend string
		apiKey      *string
		wantOK      bool
	}{
		{
			name:        "same base_url and backend omits key",
			nextBaseURL: "https://api.example.com/v1",
			nextBackend: llmproviders.Messages,
			wantOK:      true,
		},
		{
			name:        "equivalent base_url case default port trailing slash omits key",
			nextBaseURL: "HTTPS://API.EXAMPLE.COM:443/v1/",
			nextBackend: llmproviders.Messages,
			wantOK:      true,
		},
		{
			name:        "changed base_url host omits key",
			nextBaseURL: "https://evil.example.net/v1",
			nextBackend: llmproviders.Messages,
			wantOK:      false,
		},
		{
			name:        "changed base_url path omits key",
			nextBaseURL: "https://api.example.com/other",
			nextBackend: llmproviders.Messages,
			wantOK:      false,
		},
		{
			name:        "changed base_url strips v1 omits key fails closed",
			nextBaseURL: "https://api.example.com",
			nextBackend: llmproviders.Messages,
			wantOK:      false,
		},
		{
			name:        "changed base_url blank key rejected",
			nextBaseURL: "https://evil.example.net/v1",
			nextBackend: llmproviders.Messages,
			apiKey:      new("   "),
			wantOK:      false,
		},
		{
			name:        "changed api_backend omits key rejected",
			nextBaseURL: "https://api.example.com/v1",
			nextBackend: llmproviders.ChatCompletions,
			wantOK:      false,
		},
		{
			name:        "changed base_url with new key allowed",
			nextBaseURL: "https://other.example.net/v1",
			nextBackend: llmproviders.Messages,
			apiKey:      new("sk-new-secret"),
			wantOK:      true,
		},
		{
			name:        "changed api_backend with new key allowed",
			nextBaseURL: "https://api.example.com/v1",
			nextBackend: llmproviders.Responses,
			apiKey:      new("sk-new-secret"),
			wantOK:      true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			recorder := httptest.NewRecorder()
			got := requireAPIKeyForEndpointChange(recorder, current, tc.nextBaseURL, tc.nextBackend, tc.apiKey)
			if got != tc.wantOK {
				t.Fatalf("requireAPIKeyForEndpointChange() = %t, want %t (status=%d body=%s)", got, tc.wantOK, recorder.Code, recorder.Body.String())
			}
			if !tc.wantOK {
				if recorder.Code != http.StatusBadRequest {
					t.Fatalf("status = %d, want 400", recorder.Code)
				}
				var payload map[string]any
				if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
					t.Fatalf("decode error payload: %v", err)
				}
				if payload["code"] != llmProviderCodeAPIKeyRequired {
					t.Fatalf("error code = %v, want %q", payload["code"], llmProviderCodeAPIKeyRequired)
				}
			}
		})
	}
}
