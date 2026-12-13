package main

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"regexp"
	"strconv"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// subwrite enforces that billing.subscriptions is mutated solely through
// internal/subscriptionlog. It discovers sqlc write methods automatically via
// an ObjectFact exported from internal/db/gen (zero hardcoded query lists) and
// also forbids raw SQL writes to subscriptions outside internal/subscriptionlog,
// internal/db/gen, critical, tools, and tests. This rule is strict: no
// //openrails: exception is accepted.
var subwrite = &analysis.Analyzer{
	Name:      "subwrite",
	Doc:       "billing.subscriptions is mutated only through internal/subscriptionlog",
	FactTypes: []analysis.Fact{new(writesSubscriptions)},
	Run:       runSubWrite,
}

type writesSubscriptions struct{}

func (*writesSubscriptions) AFact() {}

func (*writesSubscriptions) String() string { return "writes billing.subscriptions" }

var (
	sqlLineComment = regexp.MustCompile(`--[^\n]*`)
	genSubWriteSQL = regexp.MustCompile(`(?i)\b(INSERT\s+INTO|UPDATE(?:\s+ONLY)?|DELETE\s+FROM(?:\s+ONLY)?)\s+billing\.subscriptions\b`)
	rawSubWriteSQL = regexp.MustCompile(`(?i)\b(INSERT\s+INTO|UPDATE(?:\s+ONLY)?|DELETE\s+FROM(?:\s+ONLY)?)\s+(?:billing\.)?subscriptions\b`)
)

func runSubWrite(pass *analysis.Pass) (any, error) {
	if strings.HasSuffix(pass.Pkg.Path(), ".test") {
		return nil, nil
	}
	if pass.Pkg.Path() == repo+"/internal/db/gen" {
		exportGenSubWriteFacts(pass)
		return nil, nil
	}
	if under(pass, "internal/subscriptionlog", "internal/db/gen", "critical", "tools") {
		return nil, nil
	}
	for _, f := range pass.Files {
		if isTest(pass, f) {
			continue
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.ImportSpec:
				return false
			case *ast.Ident:
				if fn, ok := pass.TypesInfo.Uses[n].(*types.Func); ok {
					var fact writesSubscriptions
					if pass.ImportObjectFact(fn, &fact) {
						pass.Reportf(n.Pos(), "writes billing.subscriptions via gen.%s: route all subscription mutations through internal/subscriptionlog", fn.Name())
					}
				}
			case *ast.BasicLit:
				if n.Kind == token.STRING {
					if s, err := strconv.Unquote(n.Value); err == nil && rawSubWriteSQL.MatchString(sqlLineComment.ReplaceAllString(s, "")) {
						pass.Reportf(n.Pos(), "raw SQL write to billing.subscriptions: route all subscription mutations through internal/subscriptionlog")
					}
				}
			}
			return true
		})
	}
	return nil, nil
}

func exportGenSubWriteFacts(pass *analysis.Pass) {
	flaggedConsts := map[*types.Const]bool{}
	for _, f := range pass.Files {
		if isTest(pass, f) {
			continue
		}
		for _, decl := range f.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				for _, name := range vs.Names {
					c, ok := pass.TypesInfo.Defs[name].(*types.Const)
					if !ok || c.Val() == nil || c.Val().Kind() != constant.String {
						continue
					}
					sql := sqlLineComment.ReplaceAllString(constant.StringVal(c.Val()), "")
					if genSubWriteSQL.MatchString(sql) {
						flaggedConsts[c] = true
					}
				}
			}
		}
	}
	if len(flaggedConsts) == 0 {
		return
	}
	for _, f := range pass.Files {
		if isTest(pass, f) {
			continue
		}
		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Recv == nil || fd.Body == nil {
				continue
			}
			fnObj, ok := pass.TypesInfo.Defs[fd.Name].(*types.Func)
			if !ok || !isQueriesMethod(fnObj) {
				continue
			}
			exported := false
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				if exported {
					return false
				}
				id, ok := n.(*ast.Ident)
				if !ok {
					return true
				}
				if c, ok := pass.TypesInfo.Uses[id].(*types.Const); ok && flaggedConsts[c] {
					pass.ExportObjectFact(fnObj, &writesSubscriptions{})
					exported = true
					return false
				}
				return true
			})
		}
	}
}

func isQueriesMethod(fn *types.Func) bool {
	recv := fn.Signature().Recv()
	if recv == nil {
		return false
	}
	t := recv.Type()
	if ptr, ok := t.(*types.Pointer); ok {
		t = ptr.Elem()
	}
	named, ok := t.(*types.Named)
	return ok && named.Obj().Name() == "Queries"
}
