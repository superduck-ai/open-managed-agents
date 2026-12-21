package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type fixtureOverlay struct {
	Replace map[string]string `json:"Replace"`
}

type baselineFixtureSource struct {
	filename  string
	functions []string
}

func (e *environment) baselineFixtureOverlay(selected scenario) (string, error) {
	if e.backendCommit == "" || (selected.Test != "TestChatPerformance" && selected.Test != "TestFilesPerformance") {
		return "", nil
	}
	overlay := fixtureOverlay{Replace: make(map[string]string)}
	fixtures := []baselineFixtureSource{
		{"admin_api_keys_mapper.sqlmap.gen.go", []string{"buildAdminAPIKeyMapperFindActiveByKeyHash", "scanAdminAPIKeyMapperFindActiveByKeyHash"}},
	}
	if selected.Test == "TestChatPerformance" {
		fixtures = append(fixtures,
			baselineFixtureSource{"code_session_mapper.sqlmap.gen.go", nil},
			baselineFixtureSource{"session_mapper.sqlmap.gen.go", []string{
				"buildSessionMapperInsert", "scanSessionMapperInsert",
				"buildSessionMapperLockSessionForEvents", "scanSessionMapperLockSessionForEvents",
			}},
			baselineFixtureSource{"session_thread_mapper.sqlmap.gen.go", nil},
			baselineFixtureSource{"session_resource_file_mapper.sqlmap.gen.go", nil},
			baselineFixtureSource{"session_resource_mapper.sqlmap.gen.go", []string{"buildSessionResourceMapperInsertDirectory"}},
			baselineFixtureSource{"managed_agent_runtime.go", []string{"TerminateManagedAgentCodeSession"}},
		)
	}
	for _, fixture := range fixtures {
		filename := fixture.filename
		reference := filepath.Join(e.directory, "backend-source", "internal", "db", filename)
		info, err := os.Stat(reference)
		if err != nil {
			return "", fmt.Errorf("baseline fixture %s: %w", filename, err)
		}
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("baseline fixture %s must be a regular file", filename)
		}
		current := filepath.Join(e.root, "internal", "db", filename)
		source, err := baselineMapperSource(current, reference, fixture.functions...)
		if err != nil {
			return "", fmt.Errorf("baseline fixture %s: %w", filename, err)
		}
		merged := filepath.Join(e.directory, "fixture-"+filename+".overlay")
		if err := os.WriteFile(merged, source, 0o600); err != nil {
			return "", err
		}
		overlay.Replace[current] = merged
	}
	path := filepath.Join(e.directory, "baseline-fixture-overlay.json")
	return path, writeJSON(path, overlay)
}

func baselineMapperSource(current, reference string, onlyFunctions ...string) ([]byte, error) {
	files := token.NewFileSet()
	candidate, err := parser.ParseFile(files, current, nil, 0)
	if err != nil {
		return nil, err
	}
	baseline, err := parser.ParseFile(files, reference, nil, 0)
	if err != nil {
		return nil, err
	}
	functions := make(map[string]*ast.FuncDecl)
	for _, declaration := range baseline.Decls {
		if function, ok := declaration.(*ast.FuncDecl); ok && baselineFunctionSelected(function.Name.Name, onlyFunctions) {
			functions[function.Name.Name] = function
		}
	}
	for _, name := range onlyFunctions {
		if functions[name] == nil {
			return nil, fmt.Errorf("reference mapper is missing %s", name)
		}
	}
	for index, declaration := range candidate.Decls {
		if function, ok := declaration.(*ast.FuncDecl); ok {
			if replacement := functions[function.Name.Name]; replacement != nil {
				candidate.Decls[index] = replacement
				delete(functions, function.Name.Name)
			}
		}
	}
	for _, name := range onlyFunctions {
		if functions[name] != nil {
			return nil, fmt.Errorf("current mapper is missing %s", name)
		}
	}
	var source bytes.Buffer
	if err := format.Node(&source, files, candidate); err != nil {
		return nil, err
	}
	return source.Bytes(), nil
}

func baselineFunctionSelected(name string, onlyFunctions []string) bool {
	if len(onlyFunctions) > 0 {
		return slices.Contains(onlyFunctions, name)
	}
	return strings.HasPrefix(name, "build") || strings.HasPrefix(name, "scan")
}
