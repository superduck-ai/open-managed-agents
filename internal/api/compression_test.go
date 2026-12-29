package api

import (
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	platformapi "github.com/superduck-ai/open-managed-agents/internal/platformapi"
)

func TestGzipMiddlewareCompressesLargeJSON(t *testing.T) {
	payload := `{"items":[` + strings.Repeat(`{"name":"open-managed-agents","enabled":true},`, 60) + `{"name":"last"}]}`
	handler := gzipMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, payload)
	}))

	req := httptest.NewRequest(http.MethodGet, "/api/directory/servers", nil)
	req.Header.Set("Accept-Encoding", "gzip, deflate")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("expected Content-Encoding gzip, got %q", got)
	}
	if !strings.Contains(rec.Header().Get("Vary"), "Accept-Encoding") {
		t.Fatalf("expected Vary Accept-Encoding, got %q", rec.Header().Values("Vary"))
	}
	if rec.Body.Len() >= len(payload) {
		t.Fatalf("expected compressed body smaller than %d, got %d", len(payload), rec.Body.Len())
	}
	reader, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatalf("open gzip reader: %v", err)
	}
	defer func() { _ = reader.Close() }()
	decoded, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("read gzip body: %v", err)
	}
	if string(decoded) != payload {
		t.Fatalf("decoded body mismatch")
	}
}

func TestGzipMiddlewareSkipsSmallResponsesAndRespectsQZero(t *testing.T) {
	handler := gzipMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))

	req := httptest.NewRequest(http.MethodGet, "/api/bootstrap", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if got := rec.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("expected no Content-Encoding for small response, got %q", got)
	}
	if rec.Body.String() != `{"ok":true}` {
		t.Fatalf("unexpected body: %q", rec.Body.String())
	}

	largePayload := strings.Repeat("a", 4096)
	largeHandler := gzipMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, largePayload)
	}))
	qZeroReq := httptest.NewRequest(http.MethodGet, "/api/test", nil)
	qZeroReq.Header.Set("Accept-Encoding", "gzip;q=0")
	qZeroRec := httptest.NewRecorder()
	largeHandler.ServeHTTP(qZeroRec, qZeroReq)
	if got := qZeroRec.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("expected no gzip when q=0, got %q", got)
	}
	if qZeroRec.Body.String() != largePayload {
		t.Fatalf("unexpected uncompressed payload")
	}
}

func TestGzipMiddlewarePreservesContentLengthAndExposesTruncatedDownloads(t *testing.T) {
	for _, writtenBytes := range []int{1023, 1024, 1025} {
		t.Run(fmt.Sprintf("truncated_at_%d_bytes", writtenBytes), func(t *testing.T) {
			server := httptest.NewServer(gzipMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				w.Header().Set("Content-Length", "4096")
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, strings.Repeat("x", writtenBytes))
			})))
			defer server.Close()

			req, err := http.NewRequest(http.MethodGet, server.URL+"/v1/files/file_1/content", nil)
			if err != nil {
				t.Fatalf("build request: %v", err)
			}
			req.Header.Set("Accept-Encoding", "gzip")
			client := &http.Client{
				Transport: &http.Transport{DisableCompression: true},
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("do request: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()

			if got := resp.Header.Get("Content-Encoding"); got != "" {
				t.Fatalf("expected uncompressed passthrough for explicit Content-Length, got %q", got)
			}
			if got := resp.Header.Get("Content-Length"); got != "4096" {
				t.Fatalf("expected Content-Length 4096, got %q", got)
			}
			body, readErr := io.ReadAll(resp.Body)
			if readErr == nil {
				t.Fatalf("expected truncated body error for %d/%d bytes, got nil error with %d bytes", writtenBytes, 4096, len(body))
			}
		})
	}
}

func TestGzipMiddlewareDirectoryServersPlainAndGzipETag304(t *testing.T) {
	r := chi.NewRouter()
	r.Use(gzipMiddleware)
	platformapi.RegisterDirectoryRoutes(r)

	plainReq := httptest.NewRequest(http.MethodGet, "/api/directory/servers", nil)
	plainRec := httptest.NewRecorder()
	r.ServeHTTP(plainRec, plainReq)
	if plainRec.Code != http.StatusOK {
		t.Fatalf("plain expected 200, got %d", plainRec.Code)
	}
	if got := plainRec.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("expected plain response, got %q", got)
	}
	plainETag := plainRec.Header().Get("ETag")
	if !strings.HasPrefix(plainETag, `W/"`) {
		t.Fatalf("expected weak ETag, got %q", plainETag)
	}

	gzipReq := httptest.NewRequest(http.MethodGet, "/api/directory/servers", nil)
	gzipReq.Header.Set("Accept-Encoding", "gzip")
	gzipReq.Header.Set("Origin", "https://oma.example.test")
	gzipRec := httptest.NewRecorder()
	r.ServeHTTP(gzipRec, gzipReq)
	if gzipRec.Code != http.StatusOK {
		t.Fatalf("gzip expected 200, got %d", gzipRec.Code)
	}
	if got := gzipRec.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("expected gzip Content-Encoding, got %q", got)
	}
	gzipETag := gzipRec.Header().Get("ETag")
	if gzipETag != plainETag {
		t.Fatalf("expected matching weak ETag across plain and gzip: %q vs %q", plainETag, gzipETag)
	}
	if got := gzipRec.Header().Get("Vary"); !strings.Contains(got, "Origin") || !strings.Contains(got, "Accept-Encoding") {
		t.Fatalf("expected Vary Origin, Accept-Encoding, got %q", got)
	}

	for _, tc := range []struct {
		name           string
		acceptEncoding string
		ifNoneMatch    string
	}{
		{name: "plain_weak_etag", acceptEncoding: "", ifNoneMatch: plainETag},
		{name: "gzip_weak_etag", acceptEncoding: "gzip", ifNoneMatch: gzipETag},
		{name: "gzip_strong_etag", acceptEncoding: "gzip", ifNoneMatch: strings.TrimPrefix(gzipETag, "W/")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/api/directory/servers", nil)
			if tc.acceptEncoding != "" {
				req.Header.Set("Accept-Encoding", tc.acceptEncoding)
			}
			req.Header.Set("If-None-Match", tc.ifNoneMatch)
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			if rec.Code != http.StatusNotModified {
				t.Fatalf("expected 304, got %d", rec.Code)
			}
			if rec.Body.Len() != 0 {
				t.Fatalf("expected empty 304 body, got %d bytes", rec.Body.Len())
			}
			if got := rec.Header().Get("Vary"); !strings.Contains(got, "Origin") || !strings.Contains(got, "Accept-Encoding") {
				t.Fatalf("expected Vary Origin, Accept-Encoding on 304, got %q", got)
			}
		})
	}
}

type recordingFlushWriter struct {
	*httptest.ResponseRecorder
	flushes int
	chunks  []string
}

func (w *recordingFlushWriter) Write(p []byte) (int, error) {
	w.chunks = append(w.chunks, string(p))
	return w.ResponseRecorder.Write(p)
}

func (w *recordingFlushWriter) WriteString(s string) (int, error) {
	return w.Write([]byte(s))
}

func (w *recordingFlushWriter) Flush() {
	w.flushes++
	w.ResponseRecorder.Flush()
}

func TestGzipMiddlewareNeverBuffersOrCompressesSSE(t *testing.T) {
	events := []string{
		"event: ping\ndata: {}\n\n",
		"event: delta\ndata: " + strings.Repeat("x", 2048) + "\n\n",
	}
	for _, tc := range []struct {
		name   string
		accept string
	}{
		{name: "with_sse_accept_header", accept: "text/event-stream"},
		{name: "without_sse_accept_header", accept: "*/*"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &recordingFlushWriter{ResponseRecorder: httptest.NewRecorder()}
			var flushesAfterFirstEvent int
			var chunksAfterFirstEvent int
			handler := gzipMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
				w.Header().Set("Cache-Control", "no-cache")
				w.WriteHeader(http.StatusOK)
				flusher, ok := w.(http.Flusher)
				if !ok {
					t.Fatal("expected http.Flusher")
				}
				_, _ = io.WriteString(w, events[0])
				flusher.Flush()
				flushesAfterFirstEvent = rec.flushes
				chunksAfterFirstEvent = len(rec.chunks)
				_, _ = io.WriteString(w, events[1])
				flusher.Flush()
			}))

			req := httptest.NewRequest(http.MethodGet, "/v1/sessions/ses_1/events/stream", nil)
			req.Header.Set("Accept", tc.accept)
			req.Header.Set("Accept-Encoding", "gzip, br")
			handler.ServeHTTP(rec, req)

			if got := rec.Header().Get("Content-Encoding"); got != "" {
				t.Fatalf("expected SSE to remain uncompressed, got Content-Encoding=%q", got)
			}
			if flushesAfterFirstEvent != 1 || chunksAfterFirstEvent == 0 {
				t.Fatalf("expected immediate flush after first SSE event, got flushes=%d chunks=%d", flushesAfterFirstEvent, chunksAfterFirstEvent)
			}
			if rec.Body.String() != events[0]+events[1] {
				t.Fatalf("expected raw SSE payload without gzip framing")
			}
		})
	}
}

func TestGzipMiddlewareFlushesStreamingJSONUncompressedWhenFlushedEarly(t *testing.T) {
	rec := &recordingFlushWriter{ResponseRecorder: httptest.NewRecorder()}
	handler := gzipMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		flusher := w.(http.Flusher)
		_, _ = io.WriteString(w, `{"chunk":1}`)
		flusher.Flush()
		_, _ = io.WriteString(w, strings.Repeat(" ", 2048))
		flusher.Flush()
	}))

	req := httptest.NewRequest(http.MethodGet, "/v1/stream", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	handler.ServeHTTP(rec, req)

	if got := rec.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("expected uncompressed passthrough after early flush, got %q", got)
	}
	if rec.flushes < 2 {
		t.Fatalf("expected flushes forwarded, got %d", rec.flushes)
	}
}

func TestCaddyfileSeparatesMissingAssetsFromSPAFallback(t *testing.T) {
	caddyfilePath := filepath.Join("..", "..", "deploy", "docker-compose", "Caddyfile")
	raw, err := os.ReadFile(caddyfilePath)
	if err != nil {
		t.Fatalf("read Caddyfile: %v", err)
	}
	content := string(raw)
	for _, required := range []string{
		"handle /assets/*",
		"@existingAsset file",
		`header Cache-Control "public, max-age=31536000, immutable"`,
		"handle @brandAssets",
		"@existingBrand file",
		`header Cache-Control "public, max-age=86400"`,
		`header Cache-Control "no-store"`,
		`respond "Not Found" 404`,
		"encode zstd gzip",
		`header Cache-Control "no-cache"`,
		"try_files {path} /index.html",
	} {
		if !strings.Contains(content, required) {
			t.Fatalf("expected Caddyfile to contain %q", required)
		}
	}
	assetsIdx := strings.Index(content, "handle /assets/*")
	brandIdx := strings.Index(content, "handle @brandAssets")
	fallbackIdx := strings.Index(content, "try_files {path} /index.html")
	if assetsIdx == -1 || brandIdx == -1 || fallbackIdx == -1 || assetsIdx >= fallbackIdx || brandIdx >= fallbackIdx {
		t.Fatalf("expected /assets/* and @brandAssets handlers before SPA fallback")
	}
}
