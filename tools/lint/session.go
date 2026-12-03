package main

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// session: nothing OpenRails runs on its pool outlives its transaction, since
// the pool may be a transaction pooler that hands the server connection to
// another client at commit. set_config is transaction-local, no SET is
// session-level, and a session advisory lock or LISTEN runs only on a session
// the caller dialed, which //openrails:session <reason> says.
var session = &analysis.Analyzer{
	Name:      "session",
	Doc:       "nothing run on the pool outlives its transaction",
	FactTypes: []analysis.Fact{new(dialedQueries)},
	Run:       runSession,
}

// dialedQueries are the sqlc methods whose SQL needs a dialed session.
type dialedQueries struct{ Names []string }

func (*dialedQueries) AFact() {}

func (f *dialedQueries) String() string { return "dialed " + strings.Join(f.Names, ",") }

const gen = repo + "/internal/db/gen"

var (
	setConfigCall = regexp.MustCompile(`(?i)\bset_config\s*\(`)
	sessionLock   = regexp.MustCompile(`(?i)\bpg_(try_)?advisory_(un)?lock(_shared)?\s*\(`)
	sqlComment    = regexp.MustCompile(`--[^\n]*`)
	queryName     = regexp.MustCompile(`^-- name: (\w+)`)
	parameter     = regexp.MustCompile(`^\$\d+::boolean$`)
)

const (
	nonLocal   = "set_config must be transaction-local (third argument true)"
	sessionSET = "a session-level SET; use SET LOCAL or set_config(..., true)"
)

func runSession(pass *analysis.Pass) (any, error) {
	except := exceptionsOf(pass, "session")
	defer except.reportUnused()
	if under(pass, "tools", "scripts") {
		return nil, nil
	}
	if pass.Pkg.Path() == gen {
		sqlcQueries(pass)
		return nil, nil
	}
	report := func(pos token.Pos, format string, args ...any) {
		if !except.excepts(pos) {
			pass.Reportf(pos, format+"; //openrails:session <reason> marks a dialed session", args...)
		}
	}
	for _, f := range pass.Files {
		if isTest(pass, f) {
			continue
		}
		embeddedSQL(pass, f)
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.BasicLit, *ast.BinaryExpr:
				v := pass.TypesInfo.Types[n.(ast.Expr)].Value
				if v == nil || v.Kind() != constant.String {
					return true
				}
				text := constant.StringVal(v)
				set, dialed := classify(text, false)
				if nonLocalSetConfig(text, false) {
					report(n.Pos(), nonLocal)
				}
				if set {
					report(n.Pos(), sessionSET)
				}
				if dialed {
					report(n.Pos(), "a session advisory lock or LISTEN needs a dialed session")
				}
				return false
			case *ast.CompositeLit:
				if named(pass.TypesInfo.TypeOf(n), gen, "SetConfigParams") && !localSetConfig(pass, n) {
					report(n.Pos(), "SetConfig must pass IsLocal: true")
				}
			case *ast.SelectorExpr:
				fn, ok := pass.TypesInfo.Uses[n.Sel].(*types.Func)
				var dialed dialedQueries
				if ok && fn.Pkg() != nil && fn.Pkg().Path() == gen && pass.ImportPackageFact(fn.Pkg(), &dialed) && slices.Contains(dialed.Names, fn.Name()) {
					report(n.Sel.Pos(), "%s holds a session lock or LISTENs; call it only on a dialed session", fn.Name())
				}
			}
			return true
		})
	}
	return nil, nil
}

// sqlcQueries checks each generated query and records the ones that need a
// dialed session; their callers say why the session is theirs.
func sqlcQueries(pass *analysis.Pass) {
	var dialed dialedQueries
	for id, obj := range pass.TypesInfo.Defs {
		c, ok := obj.(*types.Const)
		if !ok || c.Val().Kind() != constant.String {
			continue
		}
		sql := constant.StringVal(c.Val())
		name := queryName.FindStringSubmatch(sql)
		if name == nil {
			continue
		}
		set, needs := classify(sql, true)
		if nonLocalSetConfig(sql, name[1] == "SetConfig") {
			pass.Reportf(id.Pos(), "query %s: %s", name[1], nonLocal)
		}
		if set {
			pass.Reportf(id.Pos(), "query %s: %s", name[1], sessionSET)
		}
		if needs {
			dialed.Names = append(dialed.Names, name[1])
		}
	}
	if dialed.Names != nil {
		slices.Sort(dialed.Names)
		pass.ExportPackageFact(&dialed)
	}
}

// classify reports whether a text has a session-level SET, and whether it
// needs a dialed session: a session advisory lock or LISTEN. sql says the
// text is known SQL, keywords in any case, rather than any Go string.
func classify(text string, sql bool) (set, dialed bool) {
	code := sqlComment.ReplaceAllString(text, "")
	dialed = sessionLock.MatchString(code)
	for stmt := range strings.SplitSeq(code, ";") {
		if sql {
			stmt = strings.ToUpper(stmt)
		}
		word := append(strings.Fields(stmt), "", "")
		set = set || word[0] == "SET" && word[1] != "LOCAL" && word[1] != "TRANSACTION"
		dialed = dialed || word[0] == "LISTEN"
	}
	return set, dialed
}

// nonLocalSetConfig reports a set_config whose third argument is not true;
// parameterized allows the one query whose callers pass IsLocal.
func nonLocalSetConfig(text string, parameterized bool) bool {
	code := sqlComment.ReplaceAllString(text, "")
	return slices.ContainsFunc(setConfigCall.FindAllStringIndex(code, -1), func(loc []int) bool {
		args := arguments(code[loc[1]:])
		return len(args) != 3 || !strings.EqualFold(args[2], "true") && !(parameterized && parameter.MatchString(args[2]))
	})
}

// arguments splits the top-level arguments of the call whose text follows "(".
func arguments(text string) []string {
	var args []string
	depth, start := 1, 0
	for i, r := range text {
		switch r {
		case '(', '[':
			depth++
		case ')', ']':
			depth--
		case ',':
			if depth == 1 {
				args = append(args, strings.TrimSpace(text[start:i]))
				start = i + 1
			}
		}
		if depth == 0 {
			return append(args, strings.TrimSpace(text[start:i]))
		}
	}
	return append(args, strings.TrimSpace(text[start:]))
}

func localSetConfig(pass *analysis.Pass, lit *ast.CompositeLit) bool {
	for _, elt := range lit.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			if id, ok := kv.Key.(*ast.Ident); ok && id.Name == "IsLocal" {
				v := pass.TypesInfo.Types[kv.Value].Value
				return v != nil && v.Kind() == constant.Bool && constant.BoolVal(v)
			}
		}
	}
	return false
}

func named(t types.Type, path, name string) bool {
	n, ok := types.Unalias(t).(*types.Named)
	return ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == path && n.Obj().Name() == name
}

// embeddedSQL checks set_config in the .sql files a variable's //go:embed
// names: a function or trigger they define runs on the pool.
func embeddedSQL(pass *analysis.Pass, f *ast.File) {
	dir := filepath.Dir(pass.Fset.File(f.FileStart).Name())
	for _, decl := range f.Decls {
		d, ok := decl.(*ast.GenDecl)
		if !ok || d.Tok != token.VAR || d.Doc == nil {
			continue
		}
		for _, c := range d.Doc.List {
			patterns, ok := strings.CutPrefix(c.Text, "//go:embed ")
			if !ok {
				continue
			}
			for _, pattern := range strings.Fields(patterns) {
				matches, _ := filepath.Glob(filepath.Join(dir, pattern))
				for _, path := range matches {
					src, err := os.ReadFile(path)
					if err == nil && strings.HasSuffix(path, ".sql") && nonLocalSetConfig(string(src), false) {
						pass.Reportf(d.Specs[0].Pos(), "%s: %s", filepath.Base(path), nonLocal)
					}
				}
			}
		}
	}
}
