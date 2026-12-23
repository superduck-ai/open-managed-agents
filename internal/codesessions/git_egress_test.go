package codesessions

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/gitlease"
	"github.com/superduck-ai/open-managed-agents/internal/httpapi"
	"github.com/superduck-ai/open-managed-agents/internal/vaults"
)

type fixedGitLease struct {
	grant gitlease.Grant
}

func (l fixedGitLease) Verify(token string) (gitlease.Grant, error) {
	if token != "lease" {
		return gitlease.Grant{}, gitlease.ErrInvalid
	}
	return l.grant, nil
}

type gitEgressRoundTrip func(*http.Request) (*http.Response, error)

func (f gitEgressRoundTrip) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

type gitEgressFixture struct {
	handler  *Handler
	upstream []*http.Request
	bodies   []string
	status   int
	router   chi.Router
}

func newGitEgressFixture() *gitEgressFixture {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	fixture := &gitEgressFixture{status: http.StatusOK, router: chi.NewRouter()}
	fixture.handler = &Handler{logger: logger, errorAdapter: httpapi.NewErrorAdapter(logger), gitEgress: &gitEgress{
		leases: fixedGitLease{gitlease.Grant{SessionExternalID: "sesn_1", ResourceExternalID: "sesrsc_1", RepositoryURL: "https://git.example.com/acme/widgets.git"}},
		loadScope: func(context.Context, gitlease.Grant) (db.GitLeaseScope, error) {
			return db.GitLeaseScope{EnvironmentConfig: json.RawMessage(`{"type":"cloud","networking":{"type":"unrestricted"}}`), AgentSnapshot: json.RawMessage(`{}`)}, nil
		},
		authorize: func(_ context.Context, _ gitlease.Grant, header http.Header) error {
			header.Set("Authorization", "Basic injected")
			return nil
		},
		transport: gitEgressRoundTrip(func(request *http.Request) (*http.Response, error) {
			body, err := io.ReadAll(request.Body)
			if err != nil {
				return nil, err
			}
			fixture.upstream = append(fixture.upstream, request)
			fixture.bodies = append(fixture.bodies, string(body))
			header := http.Header{"Content-Type": {"application/x-git-upload-pack-result"}, "Set-Cookie": {"secret=1"}, "Location": {"https://evil.example/"}}
			return &http.Response{StatusCode: fixture.status, Header: header, Body: io.NopCloser(strings.NewReader("upstream body")), Request: request}, nil
		}),
	}}
	fixture.handler.RegisterGitEgressRoutes(fixture.router)
	return fixture
}

func (f *gitEgressFixture) request(method, path, token, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Cookie", "console=1")
	recorder := httptest.NewRecorder()
	f.router.ServeHTTP(recorder, request)
	return recorder
}

func TestGitEgressRefusals(t *testing.T) {
	for name, test := range map[string]struct {
		token string
		edit  func(*gitEgressFixture)
		want  int
	}{
		"invalid lease": {token: "other", want: http.StatusUnauthorized},
		"sandbox stopped": {token: "lease", want: http.StatusForbidden, edit: func(f *gitEgressFixture) {
			f.handler.gitEgress.loadScope = func(context.Context, gitlease.Grant) (db.GitLeaseScope, error) {
				return db.GitLeaseScope{}, db.ErrNotFound
			}
		}},
		"database down": {token: "lease", want: http.StatusServiceUnavailable, edit: func(f *gitEgressFixture) {
			f.handler.gitEgress.loadScope = func(context.Context, gitlease.Grant) (db.GitLeaseScope, error) {
				return db.GitLeaseScope{}, errors.New("connection refused")
			}
		}},
		"host not allowed": {token: "lease", want: http.StatusForbidden, edit: func(f *gitEgressFixture) {
			f.handler.gitEgress.loadScope = func(context.Context, gitlease.Grant) (db.GitLeaseScope, error) {
				return db.GitLeaseScope{EnvironmentConfig: json.RawMessage(`{"type":"cloud","networking":{"type":"limited","allowed_hosts":["other.example.com"]}}`), AgentSnapshot: json.RawMessage(`{}`)}, nil
			}
		}},
		"unreadable policy": {token: "lease", want: http.StatusForbidden, edit: func(f *gitEgressFixture) {
			f.handler.gitEgress.loadScope = func(context.Context, gitlease.Grant) (db.GitLeaseScope, error) {
				return db.GitLeaseScope{EnvironmentConfig: json.RawMessage(`[]`)}, nil
			}
		}},
		"resource removed": {token: "lease", want: http.StatusForbidden, edit: func(f *gitEgressFixture) {
			f.handler.gitEgress.authorize = func(context.Context, gitlease.Grant, http.Header) error { return vaults.ErrGitLeaseRevoked }
		}},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newGitEgressFixture()
			if test.edit != nil {
				test.edit(fixture)
			}
			recorder := fixture.request(http.MethodGet, "/advertise", test.token, "")
			if recorder.Code != test.want {
				t.Fatalf("status = %d, want %d: %s", recorder.Code, test.want, recorder.Body)
			}
			if len(fixture.upstream) != 0 {
				t.Fatal("refused request reached the repository host")
			}
		})
	}
}

func TestGitEgressLimitsRequestBodies(t *testing.T) {
	fixture := newGitEgressFixture()
	recorder := fixture.request(http.MethodPost, "/upload-pack", "lease", strings.Repeat("0", 1<<20+1))
	if recorder.Code != http.StatusBadRequest && recorder.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d", recorder.Code)
	}
	if len(fixture.upstream) != 0 {
		t.Fatal("oversized request reached the repository host")
	}
}

func TestGitEgressMapsUpstreamFailures(t *testing.T) {
	for status, want := range map[int]int{
		http.StatusUnauthorized:        http.StatusForbidden,
		http.StatusForbidden:           http.StatusForbidden,
		http.StatusNotFound:            http.StatusNotFound,
		http.StatusTooManyRequests:     http.StatusTooManyRequests,
		http.StatusMovedPermanently:    http.StatusServiceUnavailable,
		http.StatusInternalServerError: http.StatusServiceUnavailable,
	} {
		fixture := newGitEgressFixture()
		fixture.status = status
		recorder := fixture.request(http.MethodGet, "/advertise", "lease", "")
		if recorder.Code != want {
			t.Errorf("upstream %d: status = %d, want %d", status, recorder.Code, want)
		}
		if strings.Contains(recorder.Body.String(), "upstream body") || recorder.Header().Get("Location") != "" {
			t.Errorf("upstream %d: response leaks the upstream answer", status)
		}
	}
}

func TestGitEgressServesOnlyUploadPack(t *testing.T) {
	fixture := newGitEgressFixture()
	for _, path := range []string{"/receive-pack", "/upload-pack/../receive-pack", "/info/refs"} {
		if recorder := fixture.request(http.MethodPost, path, "lease", ""); recorder.Code == http.StatusOK {
			t.Errorf("%s: status = %d", path, recorder.Code)
		}
	}
	if len(fixture.upstream) != 0 {
		t.Fatal("unknown operation reached the repository host")
	}
}

func TestGitEgressForwards(t *testing.T) {
	fixture := newGitEgressFixture()
	advertise := fixture.request(http.MethodGet, "/advertise?service=git-receive-pack", "lease", "")
	upload := fixture.request(http.MethodPost, "/upload-pack", "lease", "0000")
	for _, recorder := range []*httptest.ResponseRecorder{advertise, upload} {
		if recorder.Code != http.StatusOK || recorder.Body.String() != "upstream body" {
			t.Fatalf("response = %d %q", recorder.Code, recorder.Body)
		}
		if recorder.Header().Get("Set-Cookie") != "" {
			t.Fatal("upstream cookie forwarded")
		}
	}
	wantURLs := []string{
		"https://git.example.com/acme/widgets.git/info/refs?service=git-upload-pack",
		"https://git.example.com/acme/widgets.git/git-upload-pack",
	}
	for i, request := range fixture.upstream {
		if request.URL.String() != wantURLs[i] {
			t.Errorf("URL = %s, want %s", request.URL, wantURLs[i])
		}
		if request.Header.Get("Authorization") != "Basic injected" || request.Header.Get("Cookie") != "" || request.Header.Get("Git-Protocol") != "version=2" {
			t.Errorf("headers = %v", request.Header)
		}
	}
	if fixture.bodies[1] != "0000" || fixture.upstream[1].ContentLength != 4 {
		t.Errorf("body = %q, length = %d", fixture.bodies[1], fixture.upstream[1].ContentLength)
	}
}
