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

func TestNewHTTPClientBlocksSSRFAndRedirects(t *testing.T) {
	t.Parallel()

	var internalHits atomic.Int32
	internalTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		internalHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"internal-secret-model"}]}`))
	}))
	defer internalTarget.Close()

	client := NewHTTPClient(2 * time.Second)
	for _, baseURL := range []string{
		internalTarget.URL,
		"http://169.254.169.254",
		"http://100.100.100.200",
		"https://[::ffff:169.254.169.254]",
		"https://[::ffff:127.0.0.1]",
		"https://10.0.0.1",
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		_, err := ListUpstreamModels(ctx, client, Upstream{APIBackend: Messages, BaseURL: baseURL, APIKey: "sk-test"}, config.OptionalLLMProvidersConfig{})
		cancel()
		if !errors.Is(err, networkpolicy.ErrNonPublicAddress) {
			t.Fatalf("ListUpstreamModels(%q) error = %v, want ErrNonPublicAddress", baseURL, err)
		}
	}
	if internalHits.Load() != 0 {
		t.Fatalf("internal loopback server received %d requests, want 0", internalHits.Load())
	}

	var redirectHits atomic.Int32
	redirectDest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirectHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer redirectDest.Close()

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, redirectDest.URL+"/v1/models", http.StatusFound)
	}))
	defer redirector.Close()

	insecureClient := NewHTTPClientWithConfig(2*time.Second, config.LLMProvidersConfig{AllowInsecure: true})
	_, err := ListUpstreamModels(context.Background(), insecureClient, Upstream{APIBackend: Messages, BaseURL: redirector.URL, APIKey: "sk-secret"}, config.OptionalLLMProvidersConfig{})
	if err == nil {
		t.Fatal("ListUpstreamModels on 302 redirect succeeded, want error")
	}
	if redirectHits.Load() != 0 {
		t.Fatalf("redirect destination received %d requests, want 0", redirectHits.Load())
	}

	for _, metaURL := range []string{
		"http://169.254.169.254",
		"http://100.100.100.200",
		"http://[fd00:ec2::254]",
		"http://[fd20:ce::254]",
		"http://[::ffff:169.254.169.254]",
		"http://0.0.0.0",
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		_, metaErr := ListUpstreamModels(ctx, insecureClient, Upstream{APIBackend: Messages, BaseURL: metaURL, APIKey: "sk-test"}, config.OptionalLLMProvidersConfig{})
		cancel()
		if !errors.Is(metaErr, networkpolicy.ErrNonPublicAddress) {
			t.Fatalf("allow_insecure ListUpstreamModels(%q) error = %v, want ErrNonPublicAddress", metaURL, metaErr)
		}
	}
}

func TestPublicDialerAllowedPrivateHostsAndPortPolicy(t *testing.T) {
	t.Parallel()

	policy, err := networkpolicy.NewPrivateNetworkPolicy([]string{
		"narrows-gateway.test.seewo.com",
		"seewo-ai-gateway:8080",
	})
	if err != nil {
		t.Fatalf("NewPrivateNetworkPolicy: %v", err)
	}

	resolved := map[string][]net.IPAddr{
		"narrows-gateway.test.seewo.com": {{IP: net.ParseIP("10.20.30.40")}},
		"seewo-ai-gateway":               {{IP: net.ParseIP("172.16.10.5")}},
		"public-rebind.seewo.com":        {{IP: net.ParseIP("93.184.216.34")}},
		"other-internal.test.seewo.com":  {{IP: net.ParseIP("10.20.30.41")}},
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
		"seewo-ai-gateway:8080",
	} {
		conn, dialErr := dialer.DialContext(context.Background(), "tcp", target)
		if dialErr != nil {
			t.Fatalf("DialContext(%q) error = %v, want nil", target, dialErr)
		}
		_ = conn.Close()
	}
	if len(dialed) != 2 {
		t.Fatalf("dialed count = %d, want 2 (%v)", len(dialed), dialed)
	}

	for _, target := range []string{
		"narrows-gateway.test.seewo.com:80",
		"narrows-gateway.test.seewo.com:22",
		"narrows-gateway.test.seewo.com:6379",
		"seewo-ai-gateway:22",
		"seewo-ai-gateway:80",
		"seewo-ai-gateway:443",
		"seewo-ai-gateway:5432",
		"other-internal.test.seewo.com:443",
		"10.20.30.40:443",
		"100.100.100.200:80",
		"169.254.169.254:80",
		"127.0.0.1:11434",
		"[::1]:443",
		"[::ffff:127.0.0.1]:443",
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
				{IP: net.ParseIP("fd00:ec2::254")},
				{IP: net.ParseIP("fd20:ce::254")},
				{IP: net.ParseIP("127.0.0.1")},
				{IP: net.ParseIP("::1")},
				{IP: net.ParseIP("0.0.0.0")},
				{IP: net.ParseIP("::ffff:169.254.169.254")},
				{IP: net.ParseIP("::ffff:127.0.0.1")},
				{IP: net.ParseIP("93.184.216.34")},
			}, nil
		},
		Dial: func(_ context.Context, _, address string) (net.Conn, error) {
			t.Fatalf("blocked target dial must not be attempted: %s", address)
			return nil, errors.New("unexpected dial")
		},
	}
	if _, err := metadataDialer.DialContext(context.Background(), "tcp", "seewo-ai-gateway:8080"); !errors.Is(err, networkpolicy.ErrNonPublicAddress) {
		t.Fatalf("allowlisted host resolving to metadata/loopback/public on :8080 error = %v, want ErrNonPublicAddress", err)
	}
}
