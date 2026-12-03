package e2bruntime

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	e2b "github.com/superduck-ai/e2b-go-sdk"
	"github.com/superduck-ai/e2b-go-sdk/filesystem"
)

type hugeSeekReader struct{}

func (hugeSeekReader) Read([]byte) (int, error) { return 0, io.EOF }

func (hugeSeekReader) Seek(offset int64, whence int) (int64, error) {
	if whence == io.SeekEnd {
		return multipartRewriteMaxBytes + 1, nil
	}
	return 0, nil
}

func newTestFilesystem(t *testing.T, handler http.HandlerFunc) *filesystem.Filesystem {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return filesystem.NewFilesystem(e2b.ConnectionOpts{SandboxUrl: server.URL}, "0.5.13")
}

func TestWriteSandboxFileRewritesWithMultipartWhenOctetStreamReturnsNoFileInfo(t *testing.T) {
	var octetStream, multipart int
	var multipartBody string
	files := newTestFilesystem(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.Header.Get("Content-Type"), "application/octet-stream") {
			octetStream++
			w.WriteHeader(http.StatusOK)
			return
		}
		multipart++
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read multipart body: %v", err)
		}
		multipartBody = string(body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `[{"name":"environment-manager","path":"/opt/env-runner/artifact"}]`)
	})

	err := writeSandboxFile(context.Background(), files, "/opt/env-runner/artifact", strings.NewReader("artifact-bytes"), &e2b.FilesystemWriteOpts{UseOctetStream: true})
	if err != nil {
		t.Fatalf("writeSandboxFile() error = %v, want fallback success", err)
	}
	if octetStream != 1 || multipart != 1 {
		t.Fatalf("requests octet-stream=%d multipart=%d, want 1 and 1", octetStream, multipart)
	}
	if !strings.Contains(multipartBody, "artifact-bytes") {
		t.Fatalf("multipart body does not contain the file contents")
	}
}

func TestWriteSandboxFileKeepsOctetStreamErrorWhenMultipartAlsoLacksFileInfo(t *testing.T) {
	var octetStream, multipart int
	files := newTestFilesystem(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.Header.Get("Content-Type"), "application/octet-stream") {
			octetStream++
		} else {
			multipart++
		}
		w.WriteHeader(http.StatusOK)
	})

	err := writeSandboxFile(context.Background(), files, "/opt/env-runner/artifact", strings.NewReader("artifact-bytes"), &e2b.FilesystemWriteOpts{UseOctetStream: true})
	if err == nil || strings.Count(err.Error(), writeInfoMissingMessage) != 2 {
		t.Fatalf("writeSandboxFile() error = %v, want the octet-stream error and the multipart retry error", err)
	}
	if octetStream != 1 || multipart != 1 {
		t.Fatalf("requests octet-stream=%d multipart=%d, want 1 and 1", octetStream, multipart)
	}
}

func TestWriteSandboxFileDoesNotRewriteWithoutOctetStream(t *testing.T) {
	var requests int
	files := newTestFilesystem(t, func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.WriteHeader(http.StatusOK)
	})

	err := writeSandboxFile(context.Background(), files, "/opt/env-runner/artifact", strings.NewReader("artifact-bytes"), nil)
	if err == nil || !strings.Contains(err.Error(), writeInfoMissingMessage) {
		t.Fatalf("writeSandboxFile() error = %v, want missing file info", err)
	}
	if requests != 1 {
		t.Fatalf("requests = %d, want 1", requests)
	}
}

func TestWriteSandboxFileDoesNotRewriteUnseekableReader(t *testing.T) {
	var requests int
	files := newTestFilesystem(t, func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.WriteHeader(http.StatusOK)
	})

	err := writeSandboxFile(context.Background(), files, "/opt/env-runner/artifact", io.MultiReader(strings.NewReader("artifact-bytes")), &e2b.FilesystemWriteOpts{UseOctetStream: true})
	if err == nil || !strings.Contains(err.Error(), writeInfoMissingMessage) || !strings.Contains(err.Error(), "not seekable") {
		t.Fatalf("writeSandboxFile() error = %v, want missing file info and unseekable retry cause", err)
	}
	if requests != 1 {
		t.Fatalf("requests = %d, want 1", requests)
	}
}

func TestWriteSandboxFileDoesNotRewriteOversizedReader(t *testing.T) {
	var requests int
	files := newTestFilesystem(t, func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.WriteHeader(http.StatusOK)
	})

	err := writeSandboxFile(context.Background(), files, "/opt/env-runner/artifact", hugeSeekReader{}, &e2b.FilesystemWriteOpts{UseOctetStream: true})
	if err == nil || !strings.Contains(err.Error(), writeInfoMissingMessage) || !strings.Contains(err.Error(), "too large for multipart") {
		t.Fatalf("writeSandboxFile() error = %v, want missing file info and oversized retry cause", err)
	}
	if requests != 1 {
		t.Fatalf("requests = %d, want 1", requests)
	}
}

func TestWriteSandboxFileReturnsTransportErrorWithoutRewrite(t *testing.T) {
	var requests int
	files := newTestFilesystem(t, func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.WriteHeader(http.StatusInternalServerError)
	})

	err := writeSandboxFile(context.Background(), files, "/opt/env-runner/artifact", strings.NewReader("artifact-bytes"), &e2b.FilesystemWriteOpts{UseOctetStream: true})
	if err == nil || strings.Contains(err.Error(), writeInfoMissingMessage) {
		t.Fatalf("writeSandboxFile() error = %v, want transport failure", err)
	}
	if requests != 1 {
		t.Fatalf("requests = %d, want 1", requests)
	}
}

func TestWriteSandboxFileRewritesAfterTransportConsumesFile(t *testing.T) {
	var octetStream, multipart int
	files := newTestFilesystem(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.Header.Get("Content-Type"), "application/octet-stream") {
			octetStream++
			w.WriteHeader(http.StatusOK)
			return
		}
		multipart++
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `[{"name":"environment-manager","path":"/opt/env-runner/artifact"}]`)
	})
	file, err := os.CreateTemp(t.TempDir(), "environment-manager")
	if err != nil {
		t.Fatalf("create temp artifact: %v", err)
	}
	defer file.Close()
	if _, err := file.WriteString("artifact-bytes"); err != nil {
		t.Fatalf("write temp artifact: %v", err)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		t.Fatalf("seek temp artifact: %v", err)
	}

	if err := writeSandboxFile(context.Background(), files, "/opt/env-runner/artifact", seekableUploadReader(file), &e2b.FilesystemWriteOpts{UseOctetStream: true}); err != nil {
		t.Fatalf("writeSandboxFile() error = %v, want fallback success", err)
	}
	if _, err := file.Stat(); err != nil {
		t.Fatalf("artifact file was closed by the upload: %v", err)
	}
	if octetStream != 1 || multipart != 1 {
		t.Fatalf("requests octet-stream=%d multipart=%d, want 1 and 1", octetStream, multipart)
	}
}

func TestSeekableUploadReaderKeepsSeekWithoutClose(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "environment-manager")
	if err != nil {
		t.Fatalf("create temp artifact: %v", err)
	}
	defer file.Close()
	if _, err := file.WriteString("artifact-bytes"); err != nil {
		t.Fatalf("write temp artifact: %v", err)
	}

	reader := seekableUploadReader(file)
	if _, ok := reader.(io.Closer); ok {
		t.Fatalf("seekableUploadReader() exposes Close, so the HTTP transport would close the artifact")
	}
	seeker, ok := reader.(io.Seeker)
	if !ok {
		t.Fatalf("seekableUploadReader() does not expose Seek")
	}
	if size, err := seeker.Seek(0, io.SeekEnd); err != nil || size != int64(len("artifact-bytes")) {
		t.Fatalf("seekableUploadReader().Seek(end) = %d, %v; want %d", size, err, len("artifact-bytes"))
	}
}
