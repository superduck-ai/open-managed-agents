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

func TestOAuthHTTPClientsBlockSSRFAndRedirects(t *testing.T) {
	t.Parallel()

	var hits atomic.Int32
	internalTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"leaked"}`))
	}))
	defer internalTarget.Close()

	blockedTargets := []string{
		internalTarget.URL + "/target",
		"http://169.254.169.254/latest/meta-data/",
		"http://100.100.100.200/latest/meta-data/",
		"https://[::ffff:169.254.169.254]/meta",
		"https://10.0.0.1/oauth",
	}
	for _, client := range []*http.Client{platformMCPVaultAuthHTTPClient, envOAuthTokenHTTPClient} {
		transport, ok := client.Transport.(*http.Transport)
		if !ok || transport.Proxy != nil {
			t.Fatalf("OAuth client transport must disable Proxy: %#v", client.Transport)
		}
		req, _ := http.NewRequest(http.MethodGet, "https://redirect.example.com/target", nil)
		if client.CheckRedirect == nil || !errors.Is(client.CheckRedirect(req, nil), http.ErrUseLastResponse) {
			t.Fatal("OAuth client must reject redirects with http.ErrUseLastResponse")
		}
	}

	for _, target := range blockedTargets {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		err := getPlatformMCPJSON(ctx, platformMCPVaultAuthHTTPClient, target, &map[string]any{})
		cancel()
		if !errors.Is(err, networkpolicy.ErrNonPublicAddress) {
			t.Fatalf("getPlatformMCPJSON(%q) error = %v, want ErrNonPublicAddress", target, err)
		}
		ctx, cancel = context.WithTimeout(context.Background(), 200*time.Millisecond)
		_, err = vaultsapi.ExchangeOAuthTokenEndpoint(ctx, envOAuthTokenHTTPClient, vaultsapi.OAuthTokenEndpointExchange{
			TokenEndpoint:           target,
			ClientID:                "client",
			ClientSecret:            "secret",
			TokenEndpointAuthMethod: "client_secret_post",
			Form:                    url.Values{"grant_type": {"authorization_code"}, "code": {"abc"}},
		})
		cancel()
		if !errors.Is(err, networkpolicy.ErrNonPublicAddress) {
			t.Fatalf("ExchangeOAuthTokenEndpoint(%q) error = %v, want ErrNonPublicAddress", target, err)
		}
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
	if err == nil || strings.Contains(err.Error(), leakedSecret) || err.Error() != "dynamic client registration status 400" {
		t.Fatalf("DCR error = %v, want sanitized status-only error", err)
	}
}
