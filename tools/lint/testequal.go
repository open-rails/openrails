package main

import (
	"fmt"
	"go/ast"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// testequal: a test compares meanings, not representations. testify's
// Equal, NotEqual and Exactly compare with reflect.DeepEqual, so two
// time.Time values of one instant in different zones, or with a monotonic
// reading, differ; and values of two types never match, so an Equal of
// them always fails and a NotEqual always passes. Where the package has
// same (or sameInstant for two instants), the fix calls it.
var testequal = &analysis.Analyzer{
	Name: "testequal",
	Doc:  "testify Equal, NotEqual and Exactly compare no time.Time and no two types",
	Run:  runTestEqual,
}

const testify = "github.com/stretchr/testify/"

var equalities = []string{"Equal", "Equalf", "NotEqual", "NotEqualf", "Exactly", "Exactlyf"}

func runTestEqual(pass *analysis.Pass) (any, error) {
	except := exceptionsOf(pass, "testequal")
	defer except.reportUnused()
	for _, f := range pass.Files {
		if !isTest(pass, f) {
			continue
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			fn, name := testifyCall(pass, call, equalities)
			if fn == nil {
				return true
			}
			args := call.Args
			if fn.Signature().Recv() == nil {
				args = args[1:]
			}
			if len(args) < 2 {
				return true
			}
			want, got := pass.TypesInfo.TypeOf(args[0]), pass.TypesInfo.TypeOf(args[1])
			if want == nil || got == nil {
				return true
			}
			typeName := func(t types.Type) string { return types.TypeString(t, qualifier(pass)) }
			var problem string
			switch {
			case holdsTime(want, nil) || holdsTime(got, nil):
				problem = fmt.Sprintf("compares %s by representation, not as instants", typeName(want))
			case concrete(want) && concrete(got) && !types.Identical(want, got):
				problem = fmt.Sprintf("compares %s with %s, which never match", typeName(want), typeName(got))
			default:
				return true
			}
			if except.excepts(call.Pos()) {
				return true
			}
			d := analysis.Diagnostic{Pos: call.Pos(), End: call.End(), Message: fmt.Sprintf("%s %s; //openrails:testequal <reason> excepts it", name, problem)}
			if fix := sameFix(pass, call, fn, want, got); fix != nil {
				d.SuggestedFixes = []analysis.SuggestedFix{*fix}
			}
			pass.Report(d)
			return true
		})
	}
	return nil, nil
}

// testifyCall is the testify function or method of names the call makes,
// and its name.
func testifyCall(pass *analysis.Pass, call *ast.CallExpr, names []string) (*types.Func, string) {
	var id *ast.Ident
	switch f := call.Fun.(type) {
	case *ast.SelectorExpr:
		id = f.Sel
	case *ast.Ident:
		id = f
	default:
		return nil, ""
	}
	fn, ok := pass.TypesInfo.Uses[id].(*types.Func)
	if !ok || fn.Pkg() == nil || !strings.HasPrefix(fn.Pkg().Path(), testify) || !slices.Contains(names, fn.Name()) {
		return nil, ""
	}
	return fn, fn.Pkg().Name() + "." + fn.Name()
}

// sameFix replaces a require.Equal or require.Exactly with the package's
// same, or sameInstant for two time.Time; none for NotEqual, assert's
// (which must not stop the test) or a package without the helper.
func sameFix(pass *analysis.Pass, call *ast.CallExpr, fn *types.Func, want, got types.Type) *analysis.SuggestedFix {
	if fn.Signature().Recv() != nil || fn.Pkg().Path() != testify+"require" || strings.HasPrefix(fn.Name(), "Not") {
		return nil
	}
	helper := "same"
	if isTime(want) && isTime(got) {
		helper = "sameInstant"
	}
	if _, ok := pass.Pkg.Scope().Lookup(helper).(*types.Func); !ok {
		return nil
	}
	return &analysis.SuggestedFix{
		Message:   "call " + helper,
		TextEdits: []analysis.TextEdit{{Pos: call.Fun.Pos(), End: call.Fun.End(), NewText: []byte(helper)}},
	}
}

// qualifier names a type's package by its name, the pass's own not at all.
func qualifier(pass *analysis.Pass) types.Qualifier {
	return func(p *types.Package) string {
		if p == pass.Pkg {
			return ""
		}
		return p.Name()
	}
}

func isTime(t types.Type) bool {
	named, ok := types.Unalias(t).(*types.Named)
	return ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "time" && named.Obj().Name() == "Time"
}

// holdsTime reports whether a value of t can hold a time.Time.
func holdsTime(t types.Type, seen map[types.Type]bool) bool {
	if isTime(t) {
		return true
	}
	if seen[t] {
		return false
	}
	if seen == nil {
		seen = map[types.Type]bool{}
	}
	seen[t] = true
	switch u := t.Underlying().(type) {
	case *types.Pointer:
		return holdsTime(u.Elem(), seen)
	case *types.Slice:
		return holdsTime(u.Elem(), seen)
	case *types.Array:
		return holdsTime(u.Elem(), seen)
	case *types.Map:
		return holdsTime(u.Key(), seen) || holdsTime(u.Elem(), seen)
	case *types.Struct:
		for field := range u.Fields() {
			if holdsTime(field.Type(), seen) {
				return true
			}
		}
	}
	return false
}

// concrete reports whether t is a type a value has: not an interface, a
// type parameter or untyped nil.
func concrete(t types.Type) bool {
	if basic, ok := t.(*types.Basic); ok && basic.Kind() == types.UntypedNil {
		return false
	}
	_, param := t.(*types.TypeParam)
	return !param && !types.IsInterface(t)
}
