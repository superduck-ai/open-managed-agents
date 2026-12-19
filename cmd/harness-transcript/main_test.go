package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestWriteExportAtomic(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "export.jsonl")

	err := writeExportAtomic(out, func(w io.Writer) error {
		_, _ = w.Write([]byte("partial"))
		return errors.New("boom")
	})
	if err == nil {
		t.Fatal("expected error from failing export")
	}
	if _, statErr := os.Stat(out); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("output file should not exist after failure: %v", statErr)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("expected no leftover partial files, got %v (err=%v)", entries, err)
	}

	want := "complete\n"
	if err := writeExportAtomic(out, func(w io.Writer) error {
		_, err := w.Write([]byte(want))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(out)
	if err != nil || string(got) != want {
		t.Fatalf("output content = (%q, %v), want %q", string(got), err, want)
	}
	entries, err = os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("expected only final output file, got %v (err=%v)", entries, err)
	}
}
