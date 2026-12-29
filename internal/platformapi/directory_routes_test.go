package platformapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

func TestDirectoryServersSetsWeakETagVaryAndSupports304(t *testing.T) {
	r := chi.NewRouter()
	RegisterDirectoryRoutes(r)

	noOriginReq := httptest.NewRequest(http.MethodGet, "/api/directory/servers", nil)
	noOriginRec := httptest.NewRecorder()
	r.ServeHTTP(noOriginRec, noOriginReq)

	if noOriginRec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", noOriginRec.Code)
	}
	if got := noOriginRec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("expected wildcard ACAO without Origin, got %q", got)
	}
	if got := noOriginRec.Header().Get("Vary"); got != "Origin, Accept-Encoding" {
		t.Fatalf("expected Vary Origin, Accept-Encoding without Origin, got %q", got)
	}
	etag := noOriginRec.Header().Get("ETag")
	if !strings.HasPrefix(etag, `W/"`) || !strings.HasSuffix(etag, `"`) {
		t.Fatalf("expected weak ETag W/\"...\", got %q", etag)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/directory/servers", nil)
	req.Header.Set("Origin", "https://oma.example.test")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://oma.example.test" {
		t.Fatalf("expected echoed Origin, got %q", got)
	}
	if got := rec.Header().Get("ETag"); got != etag {
		t.Fatalf("expected deterministic weak ETag %q, got %q", etag, got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=3600" {
		t.Fatalf("expected Cache-Control public, max-age=3600, got %q", got)
	}
	if got := rec.Header().Get("Vary"); got != "Origin, Accept-Encoding" {
		t.Fatalf("expected Vary Origin, Accept-Encoding, got %q", got)
	}
	if rec.Body.Len() != len(directoryServersData) {
		t.Fatalf("expected full body %d bytes, got %d", len(directoryServersData), rec.Body.Len())
	}

	for _, ifNoneMatch := range []string{etag, strings.TrimPrefix(etag, "W/"), "*"} {
		revalReq := httptest.NewRequest(http.MethodGet, "/api/directory/servers", nil)
		revalReq.Header.Set("If-None-Match", ifNoneMatch)
		revalRec := httptest.NewRecorder()
		r.ServeHTTP(revalRec, revalReq)

		if revalRec.Code != http.StatusNotModified {
			t.Fatalf("If-None-Match %q: expected 304 Not Modified, got %d", ifNoneMatch, revalRec.Code)
		}
		if revalRec.Body.Len() != 0 {
			t.Fatalf("If-None-Match %q: expected empty body for 304, got %d bytes", ifNoneMatch, revalRec.Body.Len())
		}
		if got := revalRec.Header().Get("ETag"); got != etag {
			t.Fatalf("If-None-Match %q: expected matching ETag on 304, got %q", ifNoneMatch, got)
		}
		if got := revalRec.Header().Get("Vary"); got != "Origin, Accept-Encoding" {
			t.Fatalf("If-None-Match %q: expected Vary Origin, Accept-Encoding on 304, got %q", ifNoneMatch, got)
		}
	}
}
