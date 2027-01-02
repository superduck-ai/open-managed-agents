//go:build integration || e2e || e2b_integration

package tests

import (
	"net/http"
	"strings"
	"testing"
)

func TestPlatformPrivacyConsentsRoutesRemoved(t *testing.T) {
	app := newTestAppWithStore(t, nil, newFakeStore("platform-privacy-consents-bucket"))
	defer app.close()

	for _, tc := range []struct {
		name    string
		method  string
		path    string
		body    string
		headers map[string]string
	}{
		{name: "anonymous get", method: http.MethodGet, path: "/v1/privacy-consents?prefix=cookies."},
		{name: "invalid bearer get", method: http.MethodGet, path: "/v1/privacy-consents", headers: map[string]string{"Authorization": "Bearer invalid-token"}},
		{name: "anonymous put", method: http.MethodPut, path: "/v1/privacy-consents", body: `{"consent_type":""}`},
		{name: "invalid bearer put", method: http.MethodPut, path: "/v1/privacy-consents", body: `{"consent_type":""}`, headers: map[string]string{"Authorization": "Bearer invalid-token"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var bodyReader *strings.Reader
			if tc.body != "" {
				bodyReader = strings.NewReader(tc.body)
				resp := app.platformRequestWithHeaders(t, tc.method, tc.path, bodyReader, nil, tc.headers)
				defer resp.Body.Close()
				if resp.StatusCode != http.StatusUnauthorized {
					t.Fatalf("%s %s status = %d, want 401: %s", tc.method, tc.path, resp.StatusCode, readAll(t, resp.Body))
				}
				return
			}
			resp := app.platformRequestWithHeaders(t, tc.method, tc.path, nil, nil, tc.headers)
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("%s %s status = %d, want 401: %s", tc.method, tc.path, resp.StatusCode, readAll(t, resp.Body))
			}
		})
	}

	app.seedPlatformSession(t, "privacy-consents-removed-session")
	cookies := []*http.Cookie{{Name: "sessionKey", Value: "privacy-consents-removed-session"}}
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		resp := app.platformRequest(t, method, "/v1/privacy-consents", strings.NewReader(`{"consent_type":""}`), cookies)
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("authenticated platform %s status = %d, want 404: %s", method, resp.StatusCode, readAll(t, resp.Body))
		}
	}

	for _, method := range []string{http.MethodGet, http.MethodPut} {
		resp := app.do(t, method, "/v1/privacy-consents", strings.NewReader(`{"consent_type":""}`), defaultTestKey, false, "application/json")
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("authenticated api key %s status = %d, want 404: %s", method, resp.StatusCode, readAll(t, resp.Body))
		}
	}
}
