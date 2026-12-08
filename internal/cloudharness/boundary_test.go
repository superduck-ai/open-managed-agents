package cloudharness

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestCloudHarnessDependsOnlyOnStdlib(t *testing.T) {
	const allowedSelf = "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	fset := token.NewFileSet()
	err := filepath.WalkDir(".", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || !strings.HasSuffix(path, ".go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, spec := range file.Imports {
			importPath, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return err
			}
			firstSegment, _, _ := strings.Cut(importPath, "/")
			if !strings.Contains(firstSegment, ".") {
				continue
			}
			if importPath == allowedSelf || strings.HasPrefix(importPath, allowedSelf+"/") {
				continue
			}
			t.Errorf("%s imports disallowed non-stdlib package %q", path, importPath)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
