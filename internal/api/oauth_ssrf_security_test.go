package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/networkpolicy"
	vaultsapi "github.com/superduck-ai/open-managed-agents/internal/vaults"
)

func TestPlatformMCPVaultAuthHTTPClientBlocksSSRFAndRedirects(t *testing.T) {
	t.Parallel()

	var hits atomic.Int32
	internalTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"secret":"internal-data"}`))
	}))
	defer internalTarget.Close()

	for _, targetURL := range []string{
		internalTarget.URL + "/mcp",
		"http://169.254.169.254/latest/meta-data/",
		"http://100.100.100.200/latest/meta-data/",
		"https://10.0.0.1/.well-known/oauth-protected-resource",
	} {
		t.Run("reject "+targetURL, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			err := getPlatformMCPJSON(ctx, platformMCPVaultAuthHTTPClient, targetURL, &map[string]any{})
			if !errors.Is(err, networkpolicy.ErrNonPublicAddress) {
				t.Fatalf("getPlatformMCPJSON(%q) error = %v, want ErrNonPublicAddress", targetURL, err)
			}
		})
	}
	if hits.Load() != 0 {
		t.Fatalf("internal loopback server received %d requests, want 0", hits.Load())
	}

	req, err := http.NewRequest(http.MethodGet, "https://redirect.example.com/target", nil)
	if err != nil {
		t.Fatal(err)
	}
	if platformMCPVaultAuthHTTPClient.CheckRedirect == nil {
		t.Fatal("platformMCPVaultAuthHTTPClient.CheckRedirect is nil, want http.ErrUseLastResponse")
	}
	if err := platformMCPVaultAuthHTTPClient.CheckRedirect(req, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatalf("CheckRedirect error = %v, want http.ErrUseLastResponse", err)
	}
}

func TestEnvOAuthTokenHTTPClientBlocksSSRF(t *testing.T) {
	t.Parallel()

	var hits atomic.Int32
	internalTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"leaked"}`))
	}))
	defer internalTarget.Close()

	for _, endpoint := range []string{
		internalTarget.URL + "/token",
		"http://169.254.169.254/token",
		"http://100.100.100.200/token",
		"https://10.0.0.1/token",
	} {
		t.Run("reject "+endpoint, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			_, err := vaultsapi.ExchangeOAuthTokenEndpoint(ctx, envOAuthTokenHTTPClient, vaultsapi.OAuthTokenEndpointExchange{
				TokenEndpoint:           endpoint,
				ClientID:                "client",
				ClientSecret:            "secret",
				TokenEndpointAuthMethod: "client_secret_post",
				Form:                    url.Values{"grant_type": {"authorization_code"}, "code": {"abc"}},
			})
			if !errors.Is(err, networkpolicy.ErrNonPublicAddress) {
				t.Fatalf("ExchangeOAuthTokenEndpoint(%q) error = %v, want ErrNonPublicAddress", endpoint, err)
			}
		})
	}
	if hits.Load() != 0 {
		t.Fatalf("internal loopback server received %d requests, want 0", hits.Load())
	}
}

func TestRegisterPlatformMCPOAuthClientOmitsResponseBodyFromError(t *testing.T) {
	t.Parallel()

	const leakedSecret = "SUPER_SECRET_DCR_RESPONSE_TOKEN_VALUE"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_client","debug":"` + leakedSecret + `"}`))
	}))
	defer server.Close()

	_, _, _, err := registerPlatformMCPOAuthClient(
		context.Background(),
		server.Client(),
		platformMCPOAuthDiscovery{RegistrationEndpoint: server.URL + "/register"},
		"https://console.example.com/oauth/vault/success",
		"Test MCP",
	)
	if err == nil {
		t.Fatal("registerPlatformMCPOAuthClient() succeeded on 400, want error")
	}
	if strings.Contains(err.Error(), leakedSecret) {
		t.Fatalf("DCR error leaked raw response body: %q", err.Error())
	}
	if err.Error() != "dynamic client registration status 400" {
		t.Fatalf("DCR error = %q, want %q", err.Error(), "dynamic client registration status 400")
	}
}
