package api

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

const gzipMinBytes = 1024

var gzipWriterPool = sync.Pool{
	New: func() any {
		w, _ := gzip.NewWriterLevel(io.Discard, gzip.DefaultCompression)
		return w
	},
}

func gzipMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if shouldBypassGzipRequest(r) {
			next.ServeHTTP(w, r)
			return
		}
		gw := &gzipResponseWriter{
			ResponseWriter: w,
			statusCode:     http.StatusOK,
		}
		defer gw.finish()
		next.ServeHTTP(gw, r)
	})
}

func shouldBypassGzipRequest(r *http.Request) bool {
	if r.Method == http.MethodHead || r.Method == http.MethodOptions {
		return true
	}
	if r.Header.Get("Upgrade") != "" {
		return true
	}
	if strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/event-stream") {
		return true
	}
	if strings.HasPrefix(r.URL.Path, "/connector") {
		return true
	}
	return !acceptsGzip(r.Header.Get("Accept-Encoding"))
}

func acceptsGzip(header string) bool {
	if header == "" {
		return false
	}
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		segments := strings.Split(part, ";")
		coding := strings.ToLower(strings.TrimSpace(segments[0]))
		if coding != "gzip" {
			continue
		}
		q := 1.0
		for _, param := range segments[1:] {
			kv := strings.SplitN(strings.TrimSpace(param), "=", 2)
			if len(kv) == 2 && strings.EqualFold(strings.TrimSpace(kv[0]), "q") {
				parsed, err := strconv.ParseFloat(strings.TrimSpace(kv[1]), 64)
				if err == nil {
					q = parsed
				}
			}
		}
		return q > 0
	}
	return false
}

func isCompressibleContentType(contentType string) bool {
	if contentType == "" {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		mediaType = strings.ToLower(strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0]))
	}
	mediaType = strings.ToLower(mediaType)
	if mediaType == "text/event-stream" {
		return false
	}
	switch mediaType {
	case "application/json",
		"application/javascript",
		"application/xml",
		"image/svg+xml",
		"text/plain",
		"text/html",
		"text/css",
		"text/javascript",
		"text/xml":
		return true
	default:
		return strings.HasSuffix(mediaType, "+json") || strings.HasSuffix(mediaType, "+xml")
	}
}

func appendVaryHeader(h http.Header, token string) {
	for _, existing := range h.Values("Vary") {
		for _, part := range strings.Split(existing, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return
			}
		}
	}
	h.Add("Vary", token)
}

type gzipResponseWriter struct {
	http.ResponseWriter
	statusCode    int
	wroteHeader   bool
	decided       bool
	compressing   bool
	passthrough   bool
	gzipWriter    *gzip.Writer
	pendingBuffer bytes.Buffer
}

func (w *gzipResponseWriter) WriteHeader(statusCode int) {
	if w.wroteHeader {
		return
	}
	w.statusCode = statusCode
	w.wroteHeader = true
	if w.mustPassthroughForHeaders(statusCode) {
		w.startPassthrough()
	}
}

func (w *gzipResponseWriter) mustPassthroughForHeaders(statusCode int) bool {
	if (statusCode >= 100 && statusCode < 200) || statusCode == http.StatusNoContent || statusCode == http.StatusNotModified {
		return true
	}
	header := w.Header()
	if header.Get("Content-Encoding") != "" || header.Get("Content-Length") != "" {
		return true
	}
	if ct := header.Get("Content-Type"); ct != "" && !isCompressibleContentType(ct) {
		return true
	}
	return false
}

func (w *gzipResponseWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if !w.wroteHeader {
		w.wroteHeader = true
		w.statusCode = http.StatusOK
	}
	if w.passthrough {
		return w.ResponseWriter.Write(p)
	}
	if w.compressing {
		return w.gzipWriter.Write(p)
	}
	if w.mustPassthroughForHeaders(w.statusCode) {
		w.startPassthrough()
		return w.ResponseWriter.Write(p)
	}
	ct := w.Header().Get("Content-Type")
	if ct == "" {
		ct = http.DetectContentType(p)
		if !isCompressibleContentType(ct) {
			w.startPassthrough()
			return w.ResponseWriter.Write(p)
		}
	}
	if w.pendingBuffer.Len()+len(p) < gzipMinBytes {
		return w.pendingBuffer.Write(p)
	}
	if err := w.startGzip(); err != nil {
		return 0, err
	}
	return w.gzipWriter.Write(p)
}

func (w *gzipResponseWriter) startPassthrough() {
	if w.decided {
		return
	}
	w.decided = true
	w.passthrough = true
	w.ResponseWriter.WriteHeader(w.statusCode)
	if w.pendingBuffer.Len() > 0 {
		_, _ = w.ResponseWriter.Write(w.pendingBuffer.Bytes())
		w.pendingBuffer.Reset()
	}
}

func (w *gzipResponseWriter) startGzip() error {
	if w.decided {
		return nil
	}
	w.decided = true
	w.compressing = true
	header := w.Header()
	header.Del("Content-Length")
	header.Set("Content-Encoding", "gzip")
	appendVaryHeader(header, "Accept-Encoding")
	w.ResponseWriter.WriteHeader(w.statusCode)
	gw := gzipWriterPool.Get().(*gzip.Writer)
	gw.Reset(w.ResponseWriter)
	w.gzipWriter = gw
	if w.pendingBuffer.Len() > 0 {
		if _, err := w.gzipWriter.Write(w.pendingBuffer.Bytes()); err != nil {
			return err
		}
		w.pendingBuffer.Reset()
	}
	return nil
}

func (w *gzipResponseWriter) Flush() {
	if !w.decided {
		if !w.wroteHeader {
			w.wroteHeader = true
			w.statusCode = http.StatusOK
		}
		w.startPassthrough()
	}
	if w.compressing && w.gzipWriter != nil {
		_ = w.gzipWriter.Flush()
	}
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *gzipResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hijacker, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("http.Hijacker not supported")
	}
	return hijacker.Hijack()
}

func (w *gzipResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *gzipResponseWriter) finish() {
	if w.compressing && w.gzipWriter != nil {
		_ = w.gzipWriter.Close()
		w.gzipWriter.Reset(io.Discard)
		gzipWriterPool.Put(w.gzipWriter)
		w.gzipWriter = nil
		return
	}
	if !w.decided && (w.wroteHeader || w.pendingBuffer.Len() > 0) {
		w.startPassthrough()
	}
}
