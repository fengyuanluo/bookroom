package internal_test

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found")
		}
		dir = parent
	}
}

func TestArchitectureBoundaries(t *testing.T) {
	root := moduleRoot(t)
	fset := token.NewFileSet()

	const internalAPIImport = "bookroom/internal/" + "api"
	allowedAPIImporters := map[string]bool{
		"internal/api":     true,
		"internal/httpapi": true,
		"cmd/bookroom":     true,
	}
	domainAndServiceRoots := []string{
		"internal/model",
		"internal/library",
		"internal/scrape",
		"internal/readest",
		"internal/kosync",
		"internal/opds",
		"internal/stats",
		"internal/auth",
		"internal/store",
		"internal/apperr",
		"internal/config",
		"internal/legado",
		"internal/legadoworker",
		"internal/packager",
		"internal/serial",
		"internal/searchrank",
		"internal/netutil",
		"internal/hash",
	}

	err := filepath.WalkDir(root, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "testdata" || name == "bin" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		pkgDir := filepath.ToSlash(filepath.Dir(rel))

		af, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			t.Errorf("%s: parse imports: %v", rel, err)
			return nil
		}

		isDomainOrService := slices.ContainsFunc(domainAndServiceRoots, func(prefix string) bool {
			return pkgDir == prefix || strings.HasPrefix(pkgDir, prefix+"/")
		})
		isProvider := strings.HasPrefix(pkgDir, "internal/scrape/providers/")

		for _, imp := range af.Imports {
			impPath, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				continue
			}

			// 1. Only internal/api, internal/httpapi, and cmd/bookroom may import internal/api.
			if impPath == internalAPIImport && !allowedAPIImporters[pkgDir] {
				t.Errorf("%s: forbidden import %q outside transport/entry layers (ARCH-001/015)", rel, impPath)
			}

			// 2. Metadata providers must be pure plugins: no internal/library dependency (ARCH-010/011).
			if isProvider && impPath == "bookroom/internal/library" {
				t.Errorf("%s: metadata provider must not import %q (ARCH-011)", rel, impPath)
			}

			// 3. internal/model must stay free of storage, HTTP, and OpenAPI dependencies.
			if pkgDir == "internal/model" && strings.HasPrefix(impPath, "bookroom/internal/store") {
				t.Errorf("%s: internal/model must not import %q", rel, impPath)
			}

			// 4. Domain and service layers must never depend on Gin, kin-openapi, or oapi-codegen.
			if isDomainOrService && (strings.HasPrefix(impPath, "github.com/gin-gonic/") ||
				strings.HasPrefix(impPath, "github.com/getkin/kin-openapi") ||
				strings.HasPrefix(impPath, "github.com/oapi-codegen/")) {
				t.Errorf("%s: domain/service package must not import transport dependency %q", rel, impPath)
			}

			// 5. Strict package DAG: leaf utility packages must never depend on store/services/httpapi.
			isLeaf := pkgDir == "internal/apperr" ||
				pkgDir == "internal/netutil" ||
				pkgDir == "internal/hash" ||
				pkgDir == "internal/searchrank"
			if isLeaf && (strings.HasPrefix(impPath, "bookroom/internal/httpapi") ||
				strings.HasPrefix(impPath, "bookroom/internal/store") ||
				strings.HasPrefix(impPath, "bookroom/internal/library") ||
				strings.HasPrefix(impPath, "bookroom/internal/legado") ||
				strings.HasPrefix(impPath, "bookroom/internal/serial")) {
				t.Errorf("%s: DAG violation — leaf package %s must not import %q", rel, pkgDir, impPath)
			}

			// 6. Legado engine / worker packages must stay decoupled from HTTP transport and library/serial services.
			if (pkgDir == "internal/legado" || strings.HasPrefix(pkgDir, "internal/legado/") || pkgDir == "internal/legadoworker") &&
				(strings.HasPrefix(impPath, "bookroom/internal/httpapi") ||
					strings.HasPrefix(impPath, "bookroom/internal/library") ||
					strings.HasPrefix(impPath, "bookroom/internal/serial") ||
					strings.HasPrefix(impPath, "bookroom/internal/readest")) {
				t.Errorf("%s: DAG violation — %s must not import %q", rel, pkgDir, impPath)
			}

			// 5. Retired bookroom-sdk and internal/proxy must never be re-introduced.
			if strings.HasPrefix(impPath, "github.com/fengyuanluo/bookroom-sdk") ||
				strings.HasPrefix(impPath, "bookroom/internal/proxy") {
				t.Errorf("%s: forbidden retired dependency %q", rel, impPath)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
