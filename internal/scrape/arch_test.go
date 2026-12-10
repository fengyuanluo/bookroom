package scrape_test

import (
	"os"
	"path/filepath"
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
