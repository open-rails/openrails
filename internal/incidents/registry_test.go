package incidents

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// Every type names who fixes it and how, and a proposal is a pull.* type.
func TestRegistryIsComplete(t *testing.T) {
	seen := map[string]bool{}
	for _, typ := range Types() {
		if seen[typ.Name] {
			t.Errorf("%s registered twice", typ.Name)
		}
		seen[typ.Name] = true
		if typ.Label == "" || typ.Fix == "" || !typ.Severity.Valid() || typ.Resolver == "" {
			t.Errorf("%s lacks a label, fix, severity or resolver", typ.Name)
		}
		if typ.Proposal != strings.HasPrefix(typ.Name, "pull.") {
			t.Errorf("%s: a proposal is exactly a pull.* type", typ.Name)
		}
	}
}

// A type raised anywhere is registered: every type-name constant here, and
// every incidents.Incident literal's Type that names one, in the module.
func TestEveryRaisedTypeIsRegistered(t *testing.T) {
	fset := token.NewFileSet()
	consts := map[string]string{}
	file, err := parser.ParseFile(fset, "types.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs := spec.(*ast.ValueSpec)
			for i, name := range vs.Names {
				if lit, ok := vs.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
					v, _ := strconv.Unquote(lit.Value)
					consts[name.Name] = v
					if strings.Contains(v, ".") {
						if _, ok := Lookup(v); !ok {
							t.Errorf("type constant %s = %q is not registered", name.Name, v)
						}
					}
				}
			}
		}
	}
	root := filepath.Join("..", "..")
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); path != root && (strings.HasPrefix(name, ".") || name == "node_modules" || name == "web" || name == "critical") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			// A proposal type is declared where its pass raises it.
			if vs, ok := n.(*ast.ValueSpec); ok {
				for _, v := range vs.Values {
					if lit, ok := v.(*ast.BasicLit); ok && lit.Kind == token.STRING {
						if s, _ := strconv.Unquote(lit.Value); strings.HasPrefix(s, "pull.") && !strings.Contains(s, "*") {
							if _, ok := Lookup(s); !ok {
								t.Errorf("%s declares unregistered proposal type %q", fset.Position(lit.Pos()), s)
							}
						}
					}
				}
			}
			lit, ok := n.(*ast.CompositeLit)
			if !ok || !isIncident(lit.Type) {
				return true
			}
			for _, elt := range lit.Elts {
				kv, ok := elt.(*ast.KeyValueExpr)
				if key, _ := kv.Key.(*ast.Ident); !ok || key == nil || key.Name != "Type" {
					continue
				}
				var name string
				switch v := kv.Value.(type) {
				case *ast.BasicLit:
					name, _ = strconv.Unquote(v.Value)
				case *ast.SelectorExpr:
					if pkg, ok := v.X.(*ast.Ident); ok && pkg.Name == "incidents" {
						name = consts[v.Sel.Name]
					}
				case *ast.Ident:
					name = consts[v.Name]
				}
				if _, ok := Lookup(name); name != "" && !ok {
					t.Errorf("%s raises unregistered type %q", fset.Position(kv.Pos()), name)
				}
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func isIncident(e ast.Expr) bool {
	switch v := e.(type) {
	case *ast.SelectorExpr:
		pkg, ok := v.X.(*ast.Ident)
		return ok && pkg.Name == "incidents" && v.Sel.Name == "Incident"
	case *ast.Ident:
		return v.Name == "Incident"
	}
	return false
}
