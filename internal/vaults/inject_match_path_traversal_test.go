package vaults

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestListInjectableMatchesRejectsPathTraversalAndAmbiguousPaths(t *testing.T) {
	t.Parallel()

	for _, authType := range []string{"static_bearer", "mcp_oauth"} {
		t.Run(authType, func(t *testing.T) {
			t.Parallel()
			cred := credential(authType, "https://mcp.example.com/mcp/ok", "vlt_ok")
			rootCred := credential(authType, "https://mcp.example.com/", "vlt_root")

			rejected := []struct {
				name string
				raw  string
				cred db.VaultCredential
			}{
				{"raw dotdot", "https://mcp.example.com/mcp/ok/../admin", cred},
				{"raw multi dotdot", "https://mcp.example.com/mcp/ok/../../admin", cred},
				{"trailing dotdot", "https://mcp.example.com/mcp/ok/..", cred},
				{"trailing single dot", "https://mcp.example.com/mcp/ok/.", cred},
				{"internal single dot", "https://mcp.example.com/mcp/ok/./sse", cred},
				{"internal dotdot inside prefix", "https://mcp.example.com/mcp/ok/sub/../sse", cred},
				{"encoded dotdot lower", "https://mcp.example.com/mcp/ok/%2e%2e/admin", cred},
				{"encoded dotdot upper", "https://mcp.example.com/mcp/ok/%2E%2E/admin", cred},
				{"mixed dot encoded left", "https://mcp.example.com/mcp/ok/.%2e/admin", cred},
				{"mixed dot encoded right", "https://mcp.example.com/mcp/ok/%2e./admin", cred},
				{"encoded single dot", "https://mcp.example.com/mcp/ok/%2e/sse", cred},
				{"double encoded dotdot", "https://mcp.example.com/mcp/ok/%252e%252e/admin", cred},
				{"double encoded slash", "https://mcp.example.com/mcp/ok/%252fadmin", cred},
				{"encoded slash prefix confusion", "https://mcp.example.com/mcp/ok%2fadmin", cred},
				{"encoded slash upper", "https://mcp.example.com/mcp/ok%2Fadmin", cred},
				{"dotdot encoded slash", "https://mcp.example.com/mcp/ok/..%2fadmin", cred},
				{"encoded slash dotdot", "https://mcp.example.com/mcp/ok%2f..%2fadmin", cred},
				{"raw backslash", "https://mcp.example.com/mcp/ok/..\\admin", cred},
				{"encoded backslash lower", "https://mcp.example.com/mcp/ok/..%5cadmin", cred},
				{"encoded backslash upper", "https://mcp.example.com/mcp/ok/%5C..%5Cadmin", cred},
				{"semicolon dotdot", "https://mcp.example.com/mcp/ok/..;/admin", cred},
				{"semicolon single dot", "https://mcp.example.com/mcp/ok/.;/admin", cred},
				{"encoded semicolon dotdot", "https://mcp.example.com/mcp/ok/%2e%2e;v=1/admin", cred},
				{"nul byte", "https://mcp.example.com/mcp/ok/%00/admin", cred},
				{"control char 0x1f", "https://mcp.example.com/mcp/ok/%1f/admin", cred},
				{"del char 0x7f", "https://mcp.example.com/mcp/ok/%7f/admin", cred},
				{"double leading slash", "https://mcp.example.com//mcp/ok", cred},
				{"double internal slash", "https://mcp.example.com/mcp/ok//sse", cred},
				{"double trailing slash", "https://mcp.example.com/mcp/ok//", cred},
				{"sibling prefix", "https://mcp.example.com/mcp/ok-admin", cred},
				{"other path", "https://mcp.example.com/other", cred},
				{"root cred raw dotdot", "https://mcp.example.com/../admin", rootCred},
				{"root cred encoded dotdot", "https://mcp.example.com/%2e%2e/admin", rootCred},
				{"root cred backslash", "https://mcp.example.com/..\\admin", rootCred},
				{"root cred double slash", "https://mcp.example.com//other", rootCred},
				{"root cred double root slash", "https://mcp.example.com//", rootCred},
				{"stored unsafe server url", "https://mcp.example.com/mcp/ok", credential(authType, "https://mcp.example.com/mcp/../ok", "vlt_bad")},
			}

			for _, tc := range rejected {
				t.Run("reject/"+tc.name, func(t *testing.T) {
					t.Parallel()
					matches, covered, err := listInjectableMatches(mustURL(t, tc.raw), []db.VaultCredential{tc.cred})
					if err != nil {
						t.Fatalf("unexpected error: %v", err)
					}
					if !covered {
						t.Fatalf("hostCovered = false, want true for %s", tc.raw)
					}
					if len(matches) != 0 {
						t.Fatalf("matches = %d, want 0 for %s", len(matches), tc.raw)
					}
					exactMatches, exactCovered, err := listMCPInjectableMatches(mustURL(t, tc.raw), []db.VaultCredential{tc.cred})
					if err != nil {
						t.Fatalf("exact match unexpected error: %v", err)
					}
					if !exactCovered || len(exactMatches) != 0 {
						t.Fatalf("exact matches = %d covered = %t, want 0 / true for %s", len(exactMatches), exactCovered, tc.raw)
					}
				})
			}

			accepted := []struct {
				name string
				raw  string
				cred db.VaultCredential
			}{
				{"exact path", "https://mcp.example.com/mcp/ok", cred},
				{"single trailing slash", "https://mcp.example.com/mcp/ok/", cred},
				{"child segment", "https://mcp.example.com/mcp/ok/sse", cred},
				{"dotted file segments", "https://mcp.example.com/mcp/ok/v1.0/tool.call", cred},
				{"percent space", "https://mcp.example.com/mcp/ok/a%20b", cred},
				{"percent literal", "https://mcp.example.com/mcp/ok/100%25", cred},
				{"root well-known", "https://mcp.example.com/.well-known/oauth-protected-resource", rootCred},
				{"root path", "https://mcp.example.com/", rootCred},
			}

			for _, tc := range accepted {
				t.Run("accept/"+tc.name, func(t *testing.T) {
					t.Parallel()
					matches, covered, err := listInjectableMatches(mustURL(t, tc.raw), []db.VaultCredential{tc.cred})
					if err != nil || !covered || len(matches) != 1 {
						t.Fatalf("url=%s matches=%d covered=%t err=%v, want 1 / true / nil", tc.raw, len(matches), covered, err)
					}
				})
			}
		})
	}
}

func TestSafeCredentialURLPathRejectsMalformedURLFields(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		u    *url.URL
	}{
		{"nil url", nil},
		{"opaque url", &url.URL{Scheme: "https", Host: "mcp.example.com", Opaque: "evil/path"}},
		{"asterisk path", &url.URL{Scheme: "https", Host: "mcp.example.com", Path: "*"}},
		{"mismatched rawpath double slash", &url.URL{Scheme: "https", Host: "mcp.example.com", Path: "/", RawPath: "//"}},
		{"invalid percent in rawpath", &url.URL{Scheme: "https", Host: "mcp.example.com", Path: "/mcp/ok", RawPath: "/mcp/%ZZ"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got, ok := safeCredentialURLPath(tc.u); ok {
				t.Fatalf("safeCredentialURLPath(%+v) = (%q, true), want false", tc.u, got)
			}
		})
	}
}

func TestMITMEgressRejectsPathTraversalWithoutUpstreamCall(t *testing.T) {
	t.Parallel()

	svc := newTestSecretsService(t)
	cred := sealedStaticBearerCredential(t, svc, "https://mcp.example.com/mcp/ok", "secret-bearer-token", "cred_path")
	newEgress := func() *MITMEgress {
		store := &fakeCredentialStore{
			vaultIDs:    []string{cred.VaultExternalID},
			credentials: []db.VaultCredential{cred},
		}
		injector := newTestInjector(t, svc, store, nil, time.Time{})
		return newMITMEgressForTest(nil, injector)
	}

	session := EgressSession{
		CodeSessionExternalID: "cse_path",
		OrganizationUUID:      testInjectOrgUUID,
		WorkspaceUUID:         testInjectWsUUID,
	}

	readWireRequest := func(t *testing.T, target string) *http.Request {
		t.Helper()
		raw := "GET " + target + " HTTP/1.1\r\nHost: mcp.example.com\r\n\r\n"
		req, err := http.ReadRequest(bufio.NewReader(strings.NewReader(raw)))
		if err != nil {
			t.Fatalf("ReadRequest(%q): %v", target, err)
		}
		return req
	}

	t.Run("positive authorized path injects bearer", func(t *testing.T) {
		t.Parallel()
		egress := newEgress()
		calls := 0
		gotAuth := ""
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			gotAuth = r.Header.Get("Authorization")
			w.WriteHeader(http.StatusOK)
		}))
		defer upstream.Close()

		req := readWireRequest(t, "/mcp/ok/sse")
		tripper, err := egress.Prepare(context.Background(), session, "mcp.example.com:443", req, upstream.Client().Transport)
		if err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		outReq, err := http.NewRequest(http.MethodGet, upstream.URL+"/mcp/ok/sse", nil)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		resp, err := tripper.RoundTrip(outReq)
		if err != nil {
			t.Fatalf("RoundTrip: %v", err)
		}
		resp.Body.Close()
		if calls != 1 || gotAuth != "Bearer secret-bearer-token" {
			t.Fatalf("calls=%d auth=%q", calls, gotAuth)
		}
	})

	traversalTargets := []string{
		"/mcp/ok/../admin",
		"/mcp/ok/%2e%2e/admin",
		"/mcp/ok/%2E%2E/admin",
		"/mcp/ok%2fadmin",
		"/mcp/ok/..%2fadmin",
		"/mcp/ok/..%5cadmin",
		"/mcp/ok/..;/admin",
		"/mcp/ok/%252e%252e/admin",
		"/mcp/ok/%00/admin",
		"//mcp/ok",
	}

	for _, target := range traversalTargets {
		t.Run("reject/"+target, func(t *testing.T) {
			t.Parallel()
			egress := newEgress()
			calls := 0
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls++
				w.WriteHeader(http.StatusOK)
			}))
			defer upstream.Close()

			req := readWireRequest(t, target)
			tripper, err := egress.Prepare(context.Background(), session, "mcp.example.com:443", req, upstream.Client().Transport)
			if err != nil {
				t.Fatalf("Prepare: %v", err)
			}
			outReq, err := http.NewRequest(http.MethodGet, upstream.URL, nil)
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			resp, err := tripper.RoundTrip(outReq)
			if resp != nil && resp.Body != nil {
				resp.Body.Close()
			}
			if !errors.Is(err, ErrInjectionRejected) {
				t.Fatalf("target=%s err=%v, want ErrInjectionRejected", target, err)
			}
			if calls != 0 {
				t.Fatalf("target=%s upstream received %d calls, want 0", target, calls)
			}
		})
	}
}

func TestMCPServerURLCreateRejectsTraversalPathsWithoutEcho(t *testing.T) {
	t.Parallel()

	badURLs := []string{
		"https://mcp.example.test/mcp/../admin",
		"https://mcp.example.test/mcp/%2e%2e/admin",
		"https://mcp.example.test/mcp/ok%2fadmin",
		"https://mcp.example.test/mcp/ok/..%5cadmin",
		"https://mcp.example.test/mcp/ok/..;/admin",
		"https://mcp.example.test/mcp//ok",
		"https://mcp.example.test/mcp/%00/ok",
	}
	for _, kind := range []string{"static_bearer", "mcp_oauth"} {
		for _, address := range badURLs {
			t.Run(kind+"/"+address, func(t *testing.T) {
				t.Parallel()
				raw, err := json.Marshal(map[string]string{
					"type":           kind,
					"mcp_server_url": address,
					"token":          "synthetic-token",
					"access_token":   "synthetic-access",
				})
				if err != nil {
					t.Fatalf("marshal: %v", err)
				}
				_, err = normalizeCredentialAuthForCreate(raw)
				if err == nil {
					t.Fatalf("expected error for unsafe mcp_server_url %q", address)
				}
				if strings.Contains(err.Error(), "mcp.example.test") {
					t.Fatalf("error echoed input URL: %v", err)
				}
			})
		}
	}
}

func TestGitSmartHTTPRepositoryPathRejectsTraversal(t *testing.T) {
	t.Parallel()

	rejected := []string{
		"https://gitlab.example.com/org/repo/../other/info/refs?service=git-upload-pack",
		"https://gitlab.example.com/org/repo/%2e%2e/other/info/refs?service=git-upload-pack",
		"https://gitlab.example.com/org/repo/..;/other/info/refs?service=git-upload-pack",
		"https://gitlab.example.com/org//repo/info/refs?service=git-upload-pack",
	}
	for _, raw := range rejected {
		req, err := http.NewRequest(http.MethodGet, raw, nil)
		if err != nil {
			t.Fatalf("NewRequest(%q): %v", raw, err)
		}
		if got := gitSmartHTTPRepositoryPath(req); got != "" {
			t.Fatalf("gitSmartHTTPRepositoryPath(%q) = %q, want empty", raw, got)
		}
	}
}
