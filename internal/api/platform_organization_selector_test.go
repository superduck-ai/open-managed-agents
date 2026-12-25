package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/config"
)

func TestPlatformOrganizationSelectorAcceptsQueryOnlyForTerminalHandshakes(t *testing.T) {
	server := &Server{cfg: config.Config{}}
	terminal := "/api/console/organizations/org-b/workspaces/ws/environments/env_1/terminal?organization_uuid=org-b"
	for _, tc := range []struct {
		name, path, origin, header string
		upgrade                    bool
		want                       string
	}{
		{"foreign origin", terminal, "https://evil.example.net", "", true, ""},
		{"plain GET", terminal, "https://console.example.com", "", false, ""},
		{"other console route", "/api/console/organizations/org-b/workspaces/ws/environments/options?organization_uuid=org-b", "https://console.example.com", "", true, ""},
		{"header wins", terminal, "https://console.example.com", "org-a", true, "org-a"},
		{"terminal handshake", terminal, "https://console.example.com", "", true, "org-b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, tc.path, nil)
			request.Host = "console.example.com"
			request.Header.Set("Origin", tc.origin)
			if tc.header != "" {
				request.Header.Set("X-Organization-UUID", tc.header)
			}
			if tc.upgrade {
				request.Header.Set("Connection", "Upgrade")
				request.Header.Set("Upgrade", "websocket")
			}
			if got := server.platformOrganizationSelector(request); got != tc.want {
				t.Fatalf("selector = %q, want %q", got, tc.want)
			}
		})
	}
}
