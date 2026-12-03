package main

import (
	"go/ast"
	"go/types"

	"golang.org/x/tools/go/analysis"
)

// eventually: a scenario checks a condition on its own goroutine. testify's
// Eventually and Never run each check on a goroutine of their own and return
// at their deadline while one may still run: a check reading the database
// through t.Context() then fails after the test has ended. critical/'s
// eventually, holds and await check on the test's goroutine; where the
// package has eventually, the fix calls it for require.Eventually.
var eventually = &analysis.Analyzer{
	Name: "eventually",
	Doc:  "critical scenarios wait with eventually, holds or await, not testify's Eventually or Never",
	Run:  runEventually,
}

var waits = []string{"Eventually", "Eventuallyf", "EventuallyWithT", "EventuallyWithTf", "Never", "Neverf"}

func runEventually(pass *analysis.Pass) (any, error) {
	if !under(pass, "critical") {
		return nil, nil
	}
	for _, f := range pass.Files {
		if !isTest(pass, f) {
			continue
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			fn, name := testifyCall(pass, call, waits)
			if fn == nil {
				return true
			}
			d := analysis.Diagnostic{Pos: call.Pos(), End: call.End(),
				Message: name + " checks on a goroutine that can outlive the test; use eventually, holds or await, which check on the test's"}
			_, helper := pass.Pkg.Scope().Lookup("eventually").(*types.Func)
			if helper && fn.Signature().Recv() == nil && fn.Pkg().Path() == testify+"require" && (fn.Name() == "Eventually" || fn.Name() == "Eventuallyf") {
				d.SuggestedFixes = []analysis.SuggestedFix{{Message: "call eventually",
					TextEdits: []analysis.TextEdit{{Pos: call.Fun.Pos(), End: call.Fun.End(), NewText: []byte("eventually")}}}}
			}
			pass.Report(d)
			return true
		})
	}
	return nil, nil
}
