package main

import (
	"go/ast"
	"go/token"
	"strings"

	"golang.org/x/tools/go/analysis"
)

const prefix = "//openrails:"

// exceptions are one rule's //openrails:<rule> <reason> comments in a
// package, by line: each excepts the findings on its own line.
type exceptions struct {
	pass  *analysis.Pass
	rule  string
	lines map[token.Position]token.Pos
	used  map[token.Position]bool
}

func exceptionsOf(pass *analysis.Pass, rule string) *exceptions {
	e := &exceptions{pass: pass, rule: rule, lines: map[token.Position]token.Pos{}, used: map[token.Position]bool{}}
	eachDirective(pass, func(c *ast.Comment, name, _ string) {
		if name == rule {
			e.lines[line(pass, c.Slash)] = c.Slash
		}
	})
	return e
}

// excepts reports whether an exception is on pos's line, and marks it used.
func (e *exceptions) excepts(pos token.Pos) bool {
	at := line(e.pass, pos)
	_, ok := e.lines[at]
	e.used[at] = e.used[at] || ok
	return ok
}

// reportUnused refuses an exception no finding needs.
func (e *exceptions) reportUnused() {
	for at, pos := range e.lines {
		if !e.used[at] {
			e.pass.Reportf(pos, "%s%s excepts nothing here; delete it", prefix, e.rule)
		}
	}
}

func line(pass *analysis.Pass, pos token.Pos) token.Position {
	at := pass.Fset.Position(pos)
	return token.Position{Filename: at.Filename, Line: at.Line}
}

func eachDirective(pass *analysis.Pass, fn func(c *ast.Comment, name, reason string)) {
	for _, f := range pass.Files {
		for _, g := range f.Comments {
			for _, c := range g.List {
				if rest, ok := strings.CutPrefix(c.Text, prefix); ok {
					name, reason, _ := strings.Cut(rest, " ")
					fn(c, name, strings.TrimSpace(reason))
				}
			}
		}
	}
}

// excepting is the rules a directive may name.
var excepting = map[string]bool{"clock": true, "connection": true, "pull": true, "session": true, "testequal": true}

var directive = &analysis.Analyzer{
	Name: "directive",
	Doc:  "every //openrails: directive names a rule that takes exceptions and gives a reason",
	Run: func(pass *analysis.Pass) (any, error) {
		eachDirective(pass, func(c *ast.Comment, name, reason string) {
			switch {
			case !excepting[name]:
				pass.Reportf(c.Slash, "%s%s: no rule takes this exception", prefix, name)
			case reason == "":
				pass.Reportf(c.Slash, "%s%s needs a reason", prefix, name)
			}
		})
		return nil, nil
	},
}
