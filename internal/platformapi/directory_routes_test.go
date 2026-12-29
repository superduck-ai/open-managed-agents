package platformapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
)

func TestDirectoryServersSetsETagCacheControlAndSupports304(t *testing.T) {
	r := chi.NewRouter()
	RegisterDirectoryRoutes(r)

	req := httptest.NewRequest(http.MethodGet, "/api/directory/servers", nil)
	req.Header.Set("Origin", "https://oma.example.test")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatal("expected non-empty ETag")
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=3600" {
		t.Fatalf("expected Cache-Control public, max-age=3600, got %q", got)
	}
	vary := strings.Join(rec.Header().Values("Vary"), ", ")
	if !strings.Contains(vary, "Origin") || !strings.Contains(vary, "Accept-Encoding") {
		t.Fatalf("expected Vary Origin and Accept-Encoding, got %q", vary)
	}
	if rec.Body.Len() != len(directoryServersData) {
		t.Fatalf("expected full body %d bytes, got %d", len(directoryServersData), rec.Body.Len())
	}

	revalReq := httptest.NewRequest(http.MethodGet, "/api/directory/servers", nil)
	revalReq.Header.Set("If-None-Match", etag)
	revalRec := httptest.NewRecorder()
	r.ServeHTTP(revalRec, revalReq)

	if revalRec.Code != http.StatusNotModified {
		t.Fatalf("expected 304 Not Modified, got %d", revalRec.Code)
	}
	if revalRec.Body.Len() != 0 {
		t.Fatalf("expected empty body for 304, got %d bytes", revalRec.Body.Len())
	}
	if got := revalRec.Header().Get("ETag"); got != etag {
		t.Fatalf("expected matching ETag on 304, got %q", got)
	}
}
