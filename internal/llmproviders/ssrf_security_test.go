package llmproviders

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/networkpolicy"
)

func TestNewHTTPClientBlocksSSRFByDefault(t *testing.T) {
	t.Parallel()

	var hits atomic.Int32
	internalTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"internal-secret-model"}]}`))
	}))
	defer internalTarget.Close()

	client := NewHTTPClient(2 * time.Second)
	for _, baseURL := range []string{
		internalTarget.URL,
		"http://169.254.169.254",
		"http://100.100.100.200",
		"https://10.0.0.1",
	} {
		t.Run("reject "+baseURL, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			_, err := ListUpstreamModels(ctx, client, Upstream{
				APIBackend: Messages,
				BaseURL:    baseURL,
				APIKey:     "sk-test",
			}, config.OptionalLLMProvidersConfig{})
			if !errors.Is(err, networkpolicy.ErrNonPublicAddress) {
				t.Fatalf("ListUpstreamModels(%q) error = %v, want ErrNonPublicAddress", baseURL, err)
			}
		})
	}
	if hits.Load() != 0 {
		t.Fatalf("internal loopback server received %d requests, want 0", hits.Load())
	}
}

func TestPublicDialerAllowedPrivateHostsForLLMGateways(t *testing.T) {
	t.Parallel()

	policy, err := networkpolicy.NewPrivateNetworkPolicy([]string{
		"narrows-gateway.test.seewo.com",
		"seewo-ai-gateway",
	})
	if err != nil {
		t.Fatalf("NewPrivateNetworkPolicy: %v", err)
	}

	resolved := map[string][]net.IPAddr{
		"narrows-gateway.test.seewo.com": {{IP: net.ParseIP("10.20.30.40")}},
		"seewo-ai-gateway":               {{IP: net.ParseIP("172.16.10.5")}},
		"other-internal.test.seewo.com":  {{IP: net.ParseIP("10.20.30.41")}},
		"metadata-alias.test.seewo.com":  {{IP: net.ParseIP("100.100.100.200")}},
	}
	var dialed []string
	dialer := networkpolicy.PublicDialer{
		PrivatePolicy: policy,
		Lookup: func(_ context.Context, host string) ([]net.IPAddr, error) {
			return resolved[host], nil
		},
		Dial: func(_ context.Context, _, address string) (net.Conn, error) {
			dialed = append(dialed, address)
			c1, c2 := net.Pipe()
			_ = c2.Close()
			return c1, nil
		},
	}

	for _, target := range []string{
		"narrows-gateway.test.seewo.com:443",
		"narrows-gateway.test.seewo.com:80",
		"seewo-ai-gateway:8080",
	} {
		conn, dialErr := dialer.DialContext(context.Background(), "tcp", target)
		if dialErr != nil {
			t.Fatalf("DialContext(%q) error = %v, want nil", target, dialErr)
		}
		_ = conn.Close()
	}
	if len(dialed) != 3 {
		t.Fatalf("dialed count = %d, want 3 (%v)", len(dialed), dialed)
	}

	for _, target := range []string{
		"other-internal.test.seewo.com:443",
		"other-internal.test.seewo.com:80",
		"10.20.30.40:443",
		"100.100.100.200:80",
		"169.254.169.254:80",
		"127.0.0.1:11434",
	} {
		conn, dialErr := dialer.DialContext(context.Background(), "tcp", target)
		if conn != nil {
			_ = conn.Close()
		}
		if !errors.Is(dialErr, networkpolicy.ErrNonPublicAddress) {
			t.Fatalf("DialContext(%q) error = %v, want ErrNonPublicAddress", target, dialErr)
		}
	}

	metadataDialer := networkpolicy.PublicDialer{
		PrivatePolicy: policy,
		Lookup: func(_ context.Context, _ string) ([]net.IPAddr, error) {
			return []net.IPAddr{
				{IP: net.ParseIP("100.100.100.200")},
				{IP: net.ParseIP("169.254.169.254")},
				{IP: net.ParseIP("127.0.0.1")},
			}, nil
		},
		Dial: func(_ context.Context, _, address string) (net.Conn, error) {
			t.Fatalf("metadata/loopback dial must not be attempted: %s", address)
			return nil, errors.New("unexpected dial")
		},
	}
	if _, err := metadataDialer.DialContext(context.Background(), "tcp", "narrows-gateway.test.seewo.com:443"); !errors.Is(err, networkpolicy.ErrNonPublicAddress) {
		t.Fatalf("allowlisted host resolving to metadata/loopback error = %v, want ErrNonPublicAddress", err)
	}
}
