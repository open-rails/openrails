package reconcile

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

const reconcileImportPath = "github.com/open-rails/openrails/internal/reconcile"

var driftDetectorNameRe = regexp.MustCompile(`^(Diff|Converge)[A-Z]`)

// TestDriftDetectorsHaveProductionCallers guards against dead-code reconcile
// detectors by asserting that every exported top-level Diff* and Converge*
// function in internal/reconcile/ is referenced by at least one non-test Go
// file under internal/ outside its declaring file.
func TestDriftDetectorsHaveProductionCallers(t *testing.T) {
	reconcileDir, err := os.Getwd()
	if err != nil {
		t.Fatalf("resolve reconcile package dir: %v", err)
	}
	internalDir := filepath.Clean(filepath.Join(reconcileDir, ".."))

	fset := token.NewFileSet()
	detectors := map[string]string{} // func name -> declaring file path

	entries, err := os.ReadDir(reconcileDir)
	if err != nil {
		t.Fatalf("read %s: %v", reconcileDir, err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".go") || strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		path := filepath.Join(reconcileDir, entry.Name())
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", path, err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || fn.Name == nil {
				continue
			}
			if driftDetectorNameRe.MatchString(fn.Name.Name) {
				detectors[fn.Name.Name] = path
			}
		}
	}
	if len(detectors) == 0 {
		t.Fatal("expected at least one exported Diff*/Converge* detector in internal/reconcile/")
	}

	callers := map[string][]string{}
	err = filepath.WalkDir(internalDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if d.Name() == "testdata" || strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}

		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}

		samePkg := filepath.Dir(path) == reconcileDir
		var pkgAliases map[string]bool
		dotImported := false
		if !samePkg {
			for _, imp := range file.Imports {
				impPath, err := strconv.Unquote(imp.Path.Value)
				if err != nil || impPath != reconcileImportPath {
					continue
				}
				if pkgAliases == nil {
					pkgAliases = map[string]bool{}
				}
				switch {
				case imp.Name == nil:
					pkgAliases["reconcile"] = true
				case imp.Name.Name == ".":
					dotImported = true
				case imp.Name.Name != "_":
					pkgAliases[imp.Name.Name] = true
				}
			}
			if len(pkgAliases) == 0 && !dotImported {
				return nil
			}
		}

		seenInFile := map[string]bool{}
		record := func(name string) {
			declPath, ok := detectors[name]
			if !ok || declPath == path || seenInFile[name] {
				return
			}
			seenInFile[name] = true
			rel, relErr := filepath.Rel(internalDir, path)
			if relErr != nil {
				rel = path
			}
			callers[name] = append(callers[name], filepath.ToSlash(rel))
		}

		var walk func(ast.Node)
		walk = func(n ast.Node) {
			ast.Inspect(n, func(cur ast.Node) bool {
				switch node := cur.(type) {
				case *ast.SelectorExpr:
					if !samePkg {
						if x, ok := node.X.(*ast.Ident); ok && pkgAliases[x.Name] {
							record(node.Sel.Name)
						}
					}
					walk(node.X)
					return false
				case *ast.Ident:
					if samePkg || dotImported {
						record(node.Name)
					}
				}
				return true
			})
		}
		walk(file)
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", internalDir, err)
	}

	names := make([]string, 0, len(detectors))
	for name := range detectors {
		names = append(names, name)
	}
	sort.Strings(names)

	var unwired []string
	for _, name := range names {
		if len(callers[name]) == 0 {
			rel, _ := filepath.Rel(internalDir, detectors[name])
			unwired = append(unwired, name+" ("+filepath.ToSlash(rel)+")")
		}
	}
	if len(unwired) > 0 {
		t.Fatalf("exported reconcile detectors have no non-test production caller in internal/:\n  %s", strings.Join(unwired, "\n  "))
	}
}
