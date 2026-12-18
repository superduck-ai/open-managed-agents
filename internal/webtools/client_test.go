package webtools

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/apperr"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/networkpolicy"
)

type testTransport func(*http.Request) (*http.Response, error)

func (f testTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func testClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client := server.Client()
	client.Transport = testTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "api.deepseek.com" && r.Header.Get("Authorization") != "Bearer private-test-key" {
			t.Error("missing provider credential")
		}
		if r.URL.Host != "api.deepseek.com" && r.Header.Get("Authorization") != "" {
			t.Error("credential leaked to fetched page")
		}
		clone := r.Clone(r.Context())
		clone.URL = r.URL.Clone()
		clone.URL.Scheme = "http"
		clone.URL.Host = strings.TrimPrefix(server.URL, "http://")
		response, err := http.DefaultTransport.RoundTrip(clone)
		if response != nil {
			response.Request = r
		}
		return response, err
	})
	return NewClient(NewDeepSeekSearch("private-test-key", client), client.Transport)
}

func network(t *testing.T, raw string) Policy {
	t.Helper()
	p, err := networkpolicy.ParseConfig([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return Policy{Environment: p}
}

func TestWebToolsRejectUnsafeAndInvalidInput(t *testing.T) {
	c := testClient(t, func(http.ResponseWriter, *http.Request) { t.Error("invalid input reached network") })
	p := network(t, `{}`)
	for _, u := range []string{"http://127.0.0.1", "http://127.1", "http://0x7f000001", "http://[::1]", "http://169.254.169.254", "file:///etc/passwd", "https://user:pass@example.com", "http://host.docker.internal", "http://example.com:8080"} {
		if _, err := c.Fetch(t.Context(), FetchRequest{URL: u}, p); err == nil {
			t.Errorf("accepted %s", u)
		}
	}
	for _, q := range []string{" ", strings.Repeat("中", 129)} {
		if _, err := c.Search(t.Context(), SearchRequest{Query: q}, p); err == nil {
			t.Error("accepted invalid search")
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if conn, err := publicDial(ctx, "tcp", "127.0.0.1:80"); err == nil {
		conn.Close()
		t.Fatal("private IP accepted")
	}
}

func TestWebToolsProviderFailuresAndCancellation(t *testing.T) {
	for _, status := range []int{400, 401, 402, 403, 404, 429, 500} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var calls atomic.Int32
			c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				w.WriteHeader(status)
				io.WriteString(w, "private-test-key diagnostic")
			})
			_, err := c.Search(t.Context(), SearchRequest{Query: "test"}, network(t, `{}`))
			app, ok := errors.AsType[*apperr.Error](err)
			if !ok || strings.Contains(app.PublicMessage, "private-test-key") {
				t.Fatalf("unsafe error %v", err)
			}
			want := int32(1)
			if retryable(status) {
				want = 2
			}
			if calls.Load() != want {
				t.Fatalf("calls=%d", calls.Load())
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	var count atomic.Int32
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) { count.Add(1); cancel(); w.WriteHeader(503) })
	if _, err := c.Search(ctx, SearchRequest{Query: "test"}, network(t, `{}`)); err == nil || count.Load() != 1 {
		t.Fatal("cancellation did not stop retries")
	}
	for _, raw := range []string{`broken`, `{}`, `{"results":null}`, strings.Repeat("x", (2<<20)+1)} {
		c := testClient(t, func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, raw) })
		if _, err := c.Search(t.Context(), SearchRequest{Query: "test"}, network(t, `{}`)); err == nil {
			t.Error("accepted invalid response")
		}
	}
}

func TestWebSearchFiltersSourcesWithoutLeakingProviderFields(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			Query       string `json:"query"`
			Count       int    `json:"count"`
			NeedContent bool   `json:"need_content"`
		}
		if json.UnmarshalRead(r.Body, &input) != nil || input.Query != "test" || input.NeedContent || input.Count != 10 {
			t.Error("invalid search adapter request")
		}
		io.WriteString(w, `{"results":[{"url":"https://docs.example.com/guide","title":"Docs","snippet":"body","summary":"discard","authority":3},{"url":"https://example.com"},{"url":"https://evil.example.net"}]}`)
	})
	p := network(t, `{"type":"cloud","networking":{"type":"limited","allowed_hosts":["*.example.com"]}}`)
	p.Tools = []ToolConfig{{AllowedDomains: []string{"example.com"}}, {BlockedDomains: []string{"evil.example.com"}}}
	out, err := c.Search(t.Context(), SearchRequest{Query: "test"}, p)
	if err != nil || len(out.Sources) != 1 {
		t.Fatalf("%+v %v", out, err)
	}
	raw, _ := json.Marshal(out)
	if strings.Contains(string(raw), "summary") || strings.Contains(string(raw), "authority") {
		t.Fatal("provider contract leaked")
	}
}

func TestWebFetchLimitedRedirectsBudgetAndNoPaidFetch(t *testing.T) {
	var calls atomic.Int32
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.URL.Path {
		case "/escape":
			http.Redirect(w, r, "https://blocked.example.net/body", 302)
		case "/redirect":
			http.Redirect(w, r, "https://docs.example.com/body", 302)
		default:
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			io.WriteString(w, "<title>Docs</title><script>secret()</script><h1>Hello</h1><p>"+strings.Repeat("中", 30)+"</p>")
		}
	})
	p := network(t, `{"type":"cloud","networking":{"type":"limited","allowed_hosts":["docs.example.com"]}}`)
	p.Tools = []ToolConfig{{AllowedDomains: []string{"example.com"}, MaxContentTokens: new(20)}}
	_, err := c.Fetch(t.Context(), FetchRequest{URL: "https://docs.example.com/escape"}, p)
	app, ok := errors.AsType[*apperr.Error](err)
	if !ok || app.PublicMessage != "url_not_allowed" {
		t.Fatalf("redirect escaped: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatal("denied redirect was sent")
	}
	out, err := c.Fetch(t.Context(), FetchRequest{URL: "https://docs.example.com/redirect"}, p)
	if err != nil || out.Title != "Docs" || !out.Truncated || len(out.Content) > 20 || !strings.Contains(out.FullContent, "中") || strings.Contains(out.FullContent, "secret") {
		t.Fatalf("%+v %v", out, err)
	}
	if out.URL != "https://docs.example.com/body" || !strings.HasPrefix(out.FullContent, "# Hello") {
		t.Fatalf("bad fetched content %+v", out)
	}
}

func TestFetchSizeBinaryTimeoutAndMissingSearchKey(t *testing.T) {
	if _, err := (*Client)(nil).Search(t.Context(), SearchRequest{Query: "test"}, network(t, `{}`)); err == nil {
		t.Fatal("search without key succeeded")
	}
	for _, mode := range []string{"declared", "stream", "binary", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/plain")
				switch mode {
				case "declared":
					w.Header().Set("Content-Length", "5000001")
				case "stream":
					io.WriteString(w, strings.Repeat("x", maxFetchBytes+1))
				case "binary":
					w.Header().Set("Content-Type", "image/png")
				case "cancel":
					<-r.Context().Done()
				}
			})
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
			defer cancel()
			if _, err := c.Fetch(ctx, FetchRequest{URL: "https://example.com"}, network(t, `{}`)); err == nil {
				t.Fatal("invalid fetch accepted")
			}
		})
	}
}

type searchProviderFunc func(context.Context, SearchRequest) (SearchResponse, error)

func (f searchProviderFunc) Search(ctx context.Context, input SearchRequest) (SearchResponse, error) {
	return f(ctx, input)
}

func TestReplacementSearchProviderPreservesPolicyAndCancellation(t *testing.T) {
	started := make(chan struct{})
	provider := searchProviderFunc(func(ctx context.Context, input SearchRequest) (SearchResponse, error) {
		if input.Query == "cancel" {
			close(started)
			<-ctx.Done()
			return SearchResponse{}, ctx.Err()
		}
		if input.Query != "replacement" {
			t.Errorf("provider received unnormalized query %q", input.Query)
		}
		return SearchResponse{Sources: []Source{
			{Title: "Allowed", URL: "https://docs.example.com"},
			{Title: "Blocked", URL: "https://example.net"},
			{Title: "Private", URL: "http://127.0.0.1"},
		}}, nil
	})
	client := NewClient(provider, nil)
	policy := network(t, `{"type":"cloud","networking":{"type":"limited","allowed_hosts":["docs.example.com"]}}`)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	finished := make(chan error, 1)
	go func() {
		_, err := client.Search(ctx, SearchRequest{Query: "cancel"}, policy)
		finished <- err
	}()
	<-started
	result, err := client.Search(t.Context(), SearchRequest{Query: "  replacement  "}, policy)
	if err != nil || len(result.Sources) != 1 || result.Sources[0].Title != "Allowed" {
		t.Fatalf("replacement provider bypassed policy: %+v %v", result, err)
	}
	cancel()
	if err := <-finished; !errors.Is(err, context.Canceled) {
		t.Fatalf("provider cancellation lost: %v", err)
	}
}

func TestSearchDisjointDomainPoliciesFailBeforeProvider(t *testing.T) {
	for _, lists := range [][][]string{
		{{"example.com"}, {"iana.org"}},
		{{"example.com/blog"}, {"docs.example.com/other"}},
		{{"example.com", "iana.org"}, {"docs.example.com", "other.net"}, {"iana.org"}},
	} {
		client := NewClient(searchProviderFunc(func(context.Context, SearchRequest) (SearchResponse, error) {
			t.Error("disjoint policy reached provider")
			return SearchResponse{Sources: []Source{}}, nil
		}), nil)
		policy := network(t, `{}`)
		for _, domains := range lists {
			policy.Tools = append(policy.Tools, ToolConfig{AllowedDomains: domains})
		}
		_, err := client.Search(t.Context(), SearchRequest{Query: "test"}, policy)
		app, ok := errors.AsType[*apperr.Error](err)
		if !ok || app.PublicMessage != "url_not_allowed" {
			t.Fatalf("disjoint search: %v", err)
		}
	}
}

func TestSearchOverlappingDomainsCanHaveNoResults(t *testing.T) {
	for _, lists := range [][][]string{
		{{"example.com"}, {"docs.example.com"}},
		{{"example.com/blog"}, {"docs.example.com/blog/post"}},
		{{"example.com/blog/post"}, {"docs.example.com/blog"}},
		{{"example.com", "iana.org"}, {"iana.org"}},
		{},
	} {
		calls := 0
		client := NewClient(searchProviderFunc(func(context.Context, SearchRequest) (SearchResponse, error) {
			calls++
			return SearchResponse{Sources: []Source{{URL: "https://filtered.example.net"}}}, nil
		}), nil)
		policy := network(t, `{}`)
		for _, domains := range lists {
			policy.Tools = append(policy.Tools, ToolConfig{AllowedDomains: domains})
		}
		_, err := client.Search(t.Context(), SearchRequest{Query: "test"}, policy)
		if err != nil || calls != 1 {
			t.Fatalf("overlapping policy rejected: %v calls=%d", err, calls)
		}
	}
}

func TestLoadRejectsInvalidProviderSelection(t *testing.T) {
	for _, cfg := range []config.WebToolsConfig{
		{SearchProvider: "unknown"},
		{SearchProvider: "deepseek"},
		{Providers: map[string]config.WebToolProviderConfig{"deepseek": {APIKey: "private-test-key"}}},
	} {
		if _, err := Load(cfg); err == nil || strings.Contains(err.Error(), "private-test-key") {
			t.Fatal("invalid provider configuration must fail without exposing credentials")
		}
	}
}

func TestLoadSearchProvider(t *testing.T) {
	for _, key := range []string{"", "invalid key", "invalid\nkey"} {
		if _, err := Load(config.WebToolsConfig{SearchProvider: "deepseek", Providers: map[string]config.WebToolProviderConfig{"deepseek": {APIKey: key}}}); err == nil || (key != "" && strings.Contains(err.Error(), key)) {
			t.Fatal("invalid key must be rejected without exposing it")
		}
	}
	client, err := Load(config.WebToolsConfig{})
	if err != nil || client.search != nil {
		t.Fatal("unconfigured search must remain unavailable")
	}
	client, err = Load(config.WebToolsConfig{SearchProvider: "deepseek", Providers: map[string]config.WebToolProviderConfig{"deepseek": {APIKey: " private-test-key\n"}}})
	if err != nil {
		t.Fatal(err)
	}
	provider := client.search.(*deepSeekSearch)
	provider.http.Transport = testTransport(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "Bearer private-test-key" {
			t.Error("configured credential was not forwarded")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"results":[]}`))}, nil
	})
	if _, err := client.Search(t.Context(), SearchRequest{Query: "test"}, network(t, `{}`)); err != nil {
		t.Fatal(err)
	}
}

func TestSearchIgnoresAdvisoryUserLocation(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		if strings.Contains(string(raw), "user_location") || strings.Contains(string(raw), "localization") {
			t.Error("unsupported location reached DeepSeek")
		}
		_, _ = io.WriteString(w, `{"results":[]}`)
	})
	policy := network(t, `{}`)
	policy.Tools = []ToolConfig{{Name: "web_search", UserLocation: &UserLocation{Type: "approximate", Country: "US", Timezone: "America/Los_Angeles"}}}
	result, err := client.Search(t.Context(), SearchRequest{Query: "test"}, policy)
	if err != nil || result.Sources == nil {
		t.Fatalf("search failed: %v", err)
	}
}

func TestFetchBoundsTitleIndependentlyOfContent(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, "<title>"+strings.Repeat("🦆", 50000)+"</title><p>ok</p>")
	})
	policy := network(t, `{}`)
	policy.Tools = []ToolConfig{{MaxContentTokens: new(16)}}
	page, err := client.Fetch(t.Context(), FetchRequest{URL: "https://example.com"}, policy)
	if err != nil {
		t.Fatal(err)
	}
	if page.Title != strings.Repeat("🦆", 256) || len(page.Content) > 16 {
		t.Fatalf("title bytes=%d content bytes=%d", len(page.Title), len(page.Content))
	}
}

func TestSearchEncodedPathPolicies(t *testing.T) {
	for _, tc := range []struct {
		name    string
		configs []string
		target  string
		want    int
	}{
		{"blocked encoded source", []string{`{"name":"web_search","blocked_domains":["example.com/private"]}`}, "https://example.com/pr%69vate/page", 0},
		{"blocked encoded rule", []string{`{"name":"web_search","blocked_domains":["example.com/pr%69vate"]}`}, "https://example.com/private/page", 0},
		{"case sensitive", []string{`{"name":"web_search","allowed_domains":["example.com/private"]}`}, "https://example.com/Private/page", 0},
		{"encoded intersection", []string{`{"name":"web_search","allowed_domains":["example.com/pr%69vate"]}`, `{"name":"web_search","allowed_domains":["example.com/private/page"]}`}, "https://example.com/private/page", 1},
		{"literal percent intersection", []string{`{"name":"web_search","allowed_domains":["example.com/a%25b"]}`, `{"name":"web_search","allowed_domains":["example.com/a%25b/page"]}`, `{"name":"web_search","allowed_domains":["example.com/a%25b/page"]}`}, "https://example.com/a%25b/page", 1},
		{"encoded source allowed", []string{`{"name":"web_search","allowed_domains":["example.com/private"]}`}, "https://example.com/pr%69vate/page", 1},
		{"decode once", []string{`{"name":"web_search","blocked_domains":["example.com/private"]}`}, "https://example.com/pr%2569vate/page", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := network(t, `{}`)
			for _, raw := range tc.configs {
				config, err := ParseToolConfig([]byte(raw))
				if err != nil {
					t.Fatal(err)
				}
				policy.Tools = append(policy.Tools, config)
			}
			client := NewClient(searchProviderFunc(func(context.Context, SearchRequest) (SearchResponse, error) {
				return SearchResponse{Sources: []Source{{URL: tc.target}}}, nil
			}), nil)
			result, err := client.Search(t.Context(), SearchRequest{Query: "test"}, policy)
			if err != nil || len(result.Sources) != tc.want {
				t.Fatalf("sources=%d want=%d err=%v", len(result.Sources), tc.want, err)
			}
		})
	}
}

func TestDialTargetAndDisableSSRFProtection(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")

	if conn, err := dialTarget(t.Context(), "tcp", addr, false); err == nil {
		conn.Close()
		t.Fatal("expected dialTarget with disableSSRF=false to reject loopback")
	} else if app, ok := errors.AsType[*apperr.Error](err); !ok || app.PublicMessage != "WebFetch target is not public" {
		t.Fatalf("unexpected error for disableSSRF=false: %v", err)
	}

	conn, err := dialTarget(t.Context(), "tcp", addr, true)
	if err != nil {
		t.Fatalf("dialTarget with disableSSRF=true failed: %v", err)
	}
	conn.Close()

	client := NewClient(nil, nil).WithDisableSSRFProtection(true)
	p := network(t, `{}`)
	for _, u := range []string{"http://127.0.0.1/", "http://169.254.169.254/latest/meta-data/"} {
		if _, err := client.Fetch(t.Context(), FetchRequest{URL: u}, p); err == nil {
			t.Fatalf("expected Fetch to reject literal URL %s even with disableSSRF=true", u)
		}
	}
}
