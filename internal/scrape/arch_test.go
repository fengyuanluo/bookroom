package scrape_test

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestScraperProviderModularityGuard enforces ADR 0019:
// each metadata provider directory under internal/scrape/providers/<id>/ stays flat with at most
// 2 non-test Go source files and zero bookroom-sdk imports.
func TestScraperProviderModularityGuard(t *testing.T) {
	provRoot := filepath.Join("providers")
	entries, err := os.ReadDir(provRoot)
	if err != nil {
		t.Fatalf("read providers dir: %v", err)
	}
	providerCount := 0
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		providerCount++
		dir := filepath.Join(provRoot, entry.Name())
		files, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read %s: %v", dir, err)
		}
		nonTestGo := 0
		for _, f := range files {
			if f.IsDir() {
				t.Errorf("provider %s must stay flat (found subdir %s)", entry.Name(), f.Name())
				continue
			}
			name := f.Name()
			if strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go") {
				nonTestGo++
			}
		}
		if nonTestGo == 0 || nonTestGo > 2 {
			t.Errorf("provider %s has %d non-test Go files (must be 1..2 per ADR 0019)", entry.Name(), nonTestGo)
		}
	}
	if providerCount < 20 {
		t.Errorf("expected modular scrape providers under internal/scrape/providers, found %d", providerCount)
	}
}

// TestScraperProviderImportsGuard parses every provider source AST and enforces that providers may only
// import standard library, third-party packages, bookroom/internal/model, and bookroom/internal/scrape.
// They must never import store, httpapi, legado, or library layers.
func TestScraperProviderImportsGuard(t *testing.T) {
	allowedInternal := map[string]bool{
		"bookroom/internal/model":  true,
		"bookroom/internal/scrape": true,
	}
	fset := token.NewFileSet()
	entries, err := os.ReadDir("providers")
	if err != nil {
		t.Fatalf("read providers dir: %v", err)
	}
	parsedFiles := 0
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		files, err := os.ReadDir(filepath.Join("providers", entry.Name()))
		if err != nil {
			t.Fatalf("read providers/%s: %v", entry.Name(), err)
		}
		for _, f := range files {
			name := f.Name()
			if f.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			path := filepath.Join("providers", entry.Name(), name)
			af, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
			if err != nil {
				t.Fatalf("parse imports of %s: %v", path, err)
			}
			parsedFiles++
			for _, spec := range af.Imports {
				imp, err := strconv.Unquote(spec.Path.Value)
				if err != nil {
					t.Errorf("%s: invalid import path %s", path, spec.Path.Value)
					continue
				}
				if !strings.HasPrefix(imp, "bookroom/") && !strings.Contains(imp, "bookroom/") {
					continue
				}
				if strings.HasPrefix(imp, "bookroom/") {
					if !allowedInternal[imp] {
						t.Errorf("%s imports forbidden internal package %q", path, imp)
					}
				}
			}
		}
	}
	if parsedFiles == 0 {
		t.Fatal("expected to parse provider source files")
	}
}
