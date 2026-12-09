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
	const (
		allowedSelf      = "github.com/superduck-ai/open-managed-agents/internal/cloudharness"
		extPrefix        = allowedSelf + "/ext/"
		compactionSubPk  = allowedSelf + "/ext/compaction/"
		persistenceSubPk = allowedSelf + "/ext/persistence/"
	)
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
		dir := filepath.ToSlash(filepath.Dir(path))
		isTestFile := strings.HasSuffix(path, "_test.go")
		isCoreFile := dir == "." && !isTestFile
		isCompactionPlugin := strings.HasPrefix(dir, "ext/compaction/") && !isTestFile
		isPersistencePlugin := strings.HasPrefix(dir, "ext/persistence/") && !isTestFile
		ownImportPath := allowedSelf + "/" + dir
		for _, spec := range file.Imports {
			importPath, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return err
			}
			firstSegment, _, _ := strings.Cut(importPath, "/")
			if !strings.Contains(firstSegment, ".") {
				continue
			}
			if isCoreFile && strings.HasPrefix(importPath, extPrefix) {
				t.Errorf("core file %s must not import extension package %q", path, importPath)
			}
			if isCompactionPlugin && strings.HasPrefix(importPath, compactionSubPk) && importPath != ownImportPath {
				t.Errorf("compaction plugin file %s must not import sibling compaction plugin %q", path, importPath)
			}
			if isPersistencePlugin && strings.HasPrefix(importPath, persistenceSubPk) && importPath != ownImportPath {
				t.Errorf("persistence plugin file %s must not import sibling persistence plugin %q", path, importPath)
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
