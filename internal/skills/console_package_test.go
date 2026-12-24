package skills

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestConsolePackagePreviewLimit(t *testing.T) {
	pkg, err := skillPackageFromFiles([]normalizedSkillFile{{Name: "demo/SKILL.md", Data: []byte("---\nname: demo\ndescription: Test\n---\n" + strings.Repeat("a", 256*1024))}}, MaxSkillPackageBytes, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, console := range []bool{true, false} {
		t.Run(map[bool]string{true: "console rejects unpreviewable content", false: "SDK keeps existing archive limit"}[console], func(t *testing.T) {
			var body bytes.Buffer
			writer := multipart.NewWriter(&body)
			part, err := writer.CreateFormFile("files[]", "demo.zip")
			if err != nil {
				t.Fatal(err)
			}
			if _, err = part.Write(pkg.Zip); err != nil {
				t.Fatal(err)
			}
			if err = writer.Close(); err != nil {
				t.Fatal(err)
			}
			request := httptest.NewRequest(http.MethodPost, "/", &body)
			request.Header.Set("Content-Type", writer.FormDataContentType())
			if console {
				request = request.WithContext(context.WithValue(request.Context(), consoleSkillContextKey{}, true))
			}
			_, err = readSkillPackage(httptest.NewRecorder(), request, MaxSkillPackageBytes)
			if !console {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			rejected, ok := errors.AsType[packageError](err)
			if !ok || rejected.Status != http.StatusRequestEntityTooLarge {
				t.Fatalf("expected 413 for console upload, got %v", err)
			}
		})
	}
}

func TestReadSkillPackageSizeLimits(t *testing.T) {
	if MaxSkillPackageBytes != 30*1024*1024 || legacySkillPackageBytes != 8*1024*1024 {
		t.Fatalf("unexpected limits: stable=%d legacy=%d", MaxSkillPackageBytes, legacySkillPackageBytes)
	}
	payload9MiB := make([]byte, 9*1024*1024)
	payloadOver30MiB := make([]byte, 30*1024*1024+1)
	buildRequest := func(t *testing.T, payload []byte, betaHeader string, console bool) *http.Request {
		t.Helper()
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		skillMD, err := writer.CreateFormFile("files[]", "demo/SKILL.md")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := skillMD.Write([]byte("---\nname: demo\ndescription: Test\n---\n# Demo\n")); err != nil {
			t.Fatal(err)
		}
		bin, err := writer.CreateFormFile("files[]", "demo/references/data.bin")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := bin.Write(payload); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(http.MethodPost, "/", &body)
		request.Header.Set("Content-Type", writer.FormDataContentType())
		if betaHeader != "" {
			request.Header.Set("anthropic-beta", betaHeader)
		}
		if console {
			request = request.WithContext(context.WithValue(request.Context(), consoleSkillContextKey{}, true))
		}
		return request
	}

	tests := []struct {
		name      string
		payload   []byte
		beta      string
		console   bool
		wantLimit bool
	}{
		{name: "stable allows 9 MiB", payload: payload9MiB},
		{name: "console allows 9 MiB", payload: payload9MiB, console: true},
		{name: "console allows 9 MiB even with legacy beta header", payload: payload9MiB, beta: "skills-2025-10-02", console: true},
		{name: "legacy beta rejects 9 MiB", payload: payload9MiB, beta: "skills-2025-10-02", wantLimit: true},
		{name: "stable rejects over 30 MiB", payload: payloadOver30MiB, wantLimit: true},
		{name: "console rejects over 30 MiB", payload: payloadOver30MiB, console: true, wantLimit: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := readSkillPackage(httptest.NewRecorder(), buildRequest(t, tc.payload, tc.beta, tc.console), MaxSkillPackageBytes)
			if !tc.wantLimit {
				if err != nil {
					t.Fatalf("readSkillPackage() error = %v", err)
				}
				return
			}
			rejected, ok := errors.AsType[packageError](err)
			if !ok || rejected.Status != http.StatusRequestEntityTooLarge {
				t.Fatalf("readSkillPackage() error = %v, want 413 packageError", err)
			}
		})
	}
}

func TestLoadPackageAllowsStoredArchiveBetween8And30MiB(t *testing.T) {
	var archive bytes.Buffer
	writer := zip.NewWriter(&archive)
	skillMD, err := writer.CreateHeader(&zip.FileHeader{Name: "demo/SKILL.md", Method: zip.Store})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := skillMD.Write([]byte("---\nname: demo\ndescription: Test\n---\n# Demo\n")); err != nil {
		t.Fatal(err)
	}
	payload, err := writer.CreateHeader(&zip.FileHeader{Name: "demo/payload.bin", Method: zip.Store})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := payload.Write(make([]byte, 9*1024*1024)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	data := archive.Bytes()
	sum := sha256.Sum256(data)
	pkg := skillPackage{
		Name:      "demo",
		Directory: "demo",
		Size:      int64(len(data)),
		SHA256:    hex.EncodeToString(sum[:]),
	}
	handler := NewHandler(nil, previewStore{data: data}, nil)
	loaded, err := handler.loadPackage(t.Context(), "skills", "demo.zip", pkg, MaxSkillPackageBytes)
	if err != nil {
		t.Fatalf("loadPackage() error = %v", err)
	}
	if len(loaded.Zip) != len(data) {
		t.Fatalf("loaded size = %d, want %d", len(loaded.Zip), len(data))
	}
}

func TestSkillPackageFromFilesRejectsOversizedArchive(t *testing.T) {
	skillMD := []byte("---\nname: demo\ndescription: Test\n---\n# Demo\n")
	raw := append([]byte(nil), skillMD...)
	state := sha256.Sum256([]byte("skill-archive-overhead"))
	for len(raw) < 200 {
		state = sha256.Sum256(state[:])
		remaining := 200 - len(raw)
		if remaining > len(state) {
			remaining = len(state)
		}
		raw = append(raw, state[:remaining]...)
	}
	files := []normalizedSkillFile{{Name: "demo/SKILL.md", Data: raw}}
	_, err := skillPackageFromFiles(files, int64(len(raw)), false)
	rejected, ok := errors.AsType[packageError](err)
	if !ok || rejected.Status != http.StatusRequestEntityTooLarge {
		t.Fatalf("skillPackageFromFiles() error = %v, want 413 packageError", err)
	}
	pkg, err := skillPackageFromFiles(files, 1024, false)
	if err != nil {
		t.Fatalf("skillPackageFromFiles() with sufficient budget error = %v", err)
	}
	if int64(len(pkg.Zip)) <= int64(len(raw)) || int64(len(pkg.Zip)) > 1024 {
		t.Fatalf("unexpected archive size = %d (raw=%d)", len(pkg.Zip), len(raw))
	}
}
