package vaults

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/networkpolicy"
)

func TestDefaultOAuthHTTPClientBlocksSSRFAndRedirects(t *testing.T) {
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
		"http://169.254.169.254/latest/meta-data/",
		"http://100.100.100.200/latest/meta-data/",
		"https://[::ffff:169.254.169.254]/oauth/token",
		"https://10.0.0.1/oauth/token",
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		_, err := ExchangeOAuthTokenEndpoint(ctx, nil, OAuthTokenEndpointExchange{
			TokenEndpoint:           endpoint,
			ClientID:                "client",
			ClientSecret:            "secret",
			TokenEndpointAuthMethod: "client_secret_post",
			Form:                    url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"ref"}},
		})
		cancel()
		if !errors.Is(err, networkpolicy.ErrNonPublicAddress) {
			t.Fatalf("ExchangeOAuthTokenEndpoint(%q) error = %v, want ErrNonPublicAddress", endpoint, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("internal loopback server received %d requests, want 0", hits.Load())
	}

	client := defaultOAuthHTTPClient()
	if transport, ok := client.Transport.(*http.Transport); !ok || transport.Proxy != nil {
		t.Fatalf("defaultOAuthHTTPClient transport must disable Proxy: %#v", client.Transport)
	}
	req, _ := http.NewRequest(http.MethodPost, "https://auth.example.com/token", nil)
	if client.CheckRedirect == nil || !errors.Is(client.CheckRedirect(req, nil), http.ErrUseLastResponse) {
		t.Fatal("defaultOAuthHTTPClient must reject redirects with http.ErrUseLastResponse")
	}
}
