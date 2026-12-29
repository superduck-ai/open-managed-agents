package api

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
