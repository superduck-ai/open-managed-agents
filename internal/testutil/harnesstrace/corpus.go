//go:build integration

package harnesstrace

import (
	"os"
	"path/filepath"
	"testing"
)

func Run(t *testing.T, model string, run func(*testing.T, []byte, []byte) error) {
	t.Helper()
	source, err := os.ReadFile("../../specs/cloud-harness/" + model + ".qnt")
	if err != nil {
		t.Fatal(err)
	}
	paths, err := filepath.Glob("../db/testdata/harness/" + model + "-*.json")
	if err != nil || len(paths) == 0 {
		t.Fatalf("missing traces for %s: %v", model, err)
	}
	if dir := os.Getenv("HARNESS_TRACE_DIR"); dir != "" && model != "stickyDispatch" {
		extra, err := filepath.Glob(filepath.Join(dir, model, model+"-*.json"))
		if err != nil || len(extra) == 0 {
			t.Fatalf("missing generated traces for %s: %v", model, err)
		}
		paths = append(paths, extra...)
	}
	for _, path := range paths {
		t.Run(filepath.Base(path), func(t *testing.T) {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := run(t, source, data); err != nil {
				t.Fatal(err)
			}
		})
	}
}
