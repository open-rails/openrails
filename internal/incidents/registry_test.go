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

// Every type names who fixes it and how, and each action it offers is
// approved by a permission pair of one resource's manage level.
func TestRegistryIsComplete(t *testing.T) {
	seen := map[string]bool{}
	for _, typ := range Types() {
		if seen[typ.Name] {
			t.Errorf("%s registered twice", typ.Name)
		}
		seen[typ.Name] = true
		if typ.Label == "" || typ.Fix == "" || !typ.Severity.Valid() || !typ.Audience.Valid() || typ.Resolver == "" {
			t.Errorf("%s lacks a label, fix, severity, audience or resolver", typ.Name)
		}
		if typ.Audience == AudienceOps && len(typ.Actions) > 0 {
			t.Errorf("%s has AudienceOps but declares actions %v", typ.Name, typ.Actions)
		}
		if typ.Audience == AudienceOps && strings.HasPrefix(typ.Fix, operator) {
			t.Errorf("%s has AudienceOps, so no merchant sees it, but its fix is the merchant's operator's", typ.Name)
		}
		// The deployment's inbox takes every merchant's ops notices: a grouped
		// notice's key names no merchant.
		if typ.Audience == AudienceOps && typ.Grouped {
			t.Errorf("%s has AudienceOps but is grouped", typ.Name)
		}
		for _, a := range typ.Actions {
			spec, ok := Spec(a)
			m, r := string(spec.Merchant), string(spec.Root)
			if !ok || !strings.HasPrefix(m, "merchant:") || "root:"+strings.TrimPrefix(m, "merchant:") != r || !strings.HasSuffix(m, ":manage") {
				t.Errorf("%s offers %s, approved by %s/%s: want a merchant:/root: manage pair", typ.Name, a, m, r)
			}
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
			// A pull.* or drift.* type is declared where its pass raises it.
			if vs, ok := n.(*ast.ValueSpec); ok {
				for _, v := range vs.Values {
					if lit, ok := v.(*ast.BasicLit); ok && lit.Kind == token.STRING {
						if s, _ := strconv.Unquote(lit.Value); (strings.HasPrefix(s, "pull.") || strings.HasPrefix(s, "drift.")) && !strings.Contains(s, "*") {
							if _, ok := Lookup(s); !ok {
								t.Errorf("%s declares unregistered pull/drift type %q", fset.Position(lit.Pos()), s)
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

func TestAudienceClassification(t *testing.T) {
	ops := OpsTypes()
	if len(ops) == 0 {
		t.Fatal("OpsTypes returned no ops incident types")
	}
	opsSet := make(map[string]bool, len(ops))
	for _, name := range ops {
		opsSet[name] = true
		if !IsOps(name) {
			t.Errorf("OpsTypes includes %q, but IsOps returned false", name)
		}
	}
	for _, typ := range Types() {
		wantOps := typ.Audience == AudienceOps
		if got := IsOps(typ.Name); got != wantOps {
			t.Errorf("IsOps(%q) = %v, want %v (audience=%q)", typ.Name, got, wantOps, typ.Audience)
		}
		if got := opsSet[typ.Name]; got != wantOps {
			t.Errorf("%q in OpsTypes() = %v, want %v", typ.Name, got, wantOps)
		}
	}
	if IsOps("unknown.type") {
		t.Error("IsOps returned true for unregistered type")
	}
	if Audience("").Valid() || Audience("other").Valid() {
		t.Error("Audience.Valid accepted invalid value")
	}
}

func TestDriftStillBillingCanceledDefaultSeverity(t *testing.T) {
	typ, ok := Lookup(DriftStillBillingCanceled)
	if !ok {
		t.Fatalf("%s is not registered", DriftStillBillingCanceled)
	}
	if typ.Severity != High {
		t.Errorf("%s severity = %q, want %q", DriftStillBillingCanceled, typ.Severity, High)
	}
}
