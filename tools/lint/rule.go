package main

import (
	"go/ast"
	"go/token"
	"go/types"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// A rule refuses, in the packages it covers, references to some functions,
// imports of some packages and string literals matching a pattern. Unless it
// is strict, //openrails:<name> <reason> excepts a finding.
type rule struct {
	name, doc, why string
	covers         func(*analysis.Pass) bool
	funcs          []string // package path + "." + name
	imports        []string
	literal        *regexp.Regexp
	tests          bool // _test.go files too
	strict         bool
}

func (r *rule) analyzer() *analysis.Analyzer {
	return &analysis.Analyzer{Name: r.name, Doc: r.doc, Run: r.run}
}

func (r *rule) run(pass *analysis.Pass) (any, error) {
	var except *exceptions
	if !r.strict {
		except = exceptionsOf(pass, r.name)
		defer except.reportUnused()
	}
	if !r.covers(pass) {
		return nil, nil
	}
	report := func(pos token.Pos, what string) {
		if except == nil || !except.excepts(pos) {
			pass.Reportf(pos, "%s: %s", what, r.why)
		}
	}
	for _, f := range pass.Files {
		if !r.tests && isTest(pass, f) {
			continue
		}
		for _, spec := range f.Imports {
			if path, _ := strconv.Unquote(spec.Path.Value); slices.Contains(r.imports, path) {
				report(spec.Pos(), "imports "+path)
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.Ident:
				if fn, ok := pass.TypesInfo.Uses[n].(*types.Func); ok && fn.Pkg() != nil && fn.Signature().Recv() == nil &&
					slices.Contains(r.funcs, fn.Pkg().Path()+"."+fn.Name()) {
					report(n.Pos(), fn.Pkg().Name()+"."+fn.Name())
				}
			case *ast.BasicLit:
				if s, err := strconv.Unquote(n.Value); err == nil && n.Kind == token.STRING && r.literal != nil && r.literal.MatchString(s) {
					report(n.Pos(), r.literal.FindString(s))
				}
			}
			return true
		})
	}
	return nil, nil
}

const repo = "github.com/open-rails/openrails"

// under reports whether the package is one of the repository's dirs or below one.
func under(pass *analysis.Pass, dirs ...string) bool {
	return slices.ContainsFunc(dirs, func(dir string) bool {
		p := strings.TrimSuffix(pass.Pkg.Path(), "_test")
		return p == repo+"/"+dir || strings.HasPrefix(p, repo+"/"+dir+"/")
	})
}

// library reports whether the package is the embedded library: the root
// module, not a command.
func library(pass *analysis.Pass) bool {
	if pass.Pkg.Name() == "main" {
		return false
	}
	if pass.Module != nil && pass.Module.Path != "" {
		return pass.Module.Path == repo
	}
	return pass.Pkg.Path() == repo || strings.HasPrefix(pass.Pkg.Path(), repo+"/")
}

func isTest(pass *analysis.Pass, f *ast.File) bool {
	return strings.HasSuffix(pass.Fset.File(f.FileStart).Name(), "_test.go")
}

var (
	clock = &rule{
		name: "clock",
		doc:  "billing decision code reads the clock it is given, not the physical clock",
		why:  "billing decisions read the injected clock; //openrails:clock <reason> marks a physical-time boundary",
		covers: func(pass *analysis.Pass) bool {
			return under(pass, "internal/modules", "internal/river", "internal/http/handlers", "internal/reconcile", "internal/intents", "internal/service", "internal/rails", "internal/custodians")
		},
		funcs:   []string{"time.Now", "github.com/jonboulle/clockwork.NewRealClock"},
		literal: regexp.MustCompile(`\bNOW\(\)|\bCURRENT_TIMESTAMP\b`),
	}
	connection = &rule{
		name:   "connection",
		doc:    "the library borrows every connection through Deps",
		why:    "the library opens no connection; the host passes it in Deps",
		covers: library,
		funcs: []string{
			"github.com/jackc/pgx/v5/pgxpool.New", "github.com/jackc/pgx/v5/pgxpool.NewWithConfig",
			"github.com/redis/go-redis/v9.NewClient", "github.com/redis/go-redis/v9.NewUniversalClient",
			"github.com/redis/go-redis/v9.NewClusterClient", "github.com/redis/go-redis/v9.NewFailoverClient",
			"github.com/redis/go-redis/v9.NewSentinelClient", "github.com/hashicorp/vault/api.NewClient",
		},
		imports: []string{"github.com/open-rails/helpers/vault", "github.com/open-rails/helpers/smtp"},
	}
	pull = &rule{
		name:   "pull",
		doc:    "one pull entry point: the reconcile engine is built only where a directive says why",
		why:    "only the provider refresh job builds the reconcile engine",
		covers: func(pass *analysis.Pass) bool { return !under(pass, "internal/reconcile") },
		funcs:  []string{repo + "/internal/reconcile.NewEngine"},
	}
	logging = &rule{
		name:   "logging",
		doc:    "outside internal/logx and commands, code logs only through the *slog.Logger it is given",
		why:    "log through the injected *slog.Logger",
		covers: func(pass *analysis.Pass) bool { return pass.Pkg.Name() != "main" && !under(pass, "internal/logx") },
		funcs: []string{
			"log/slog.Default", "log/slog.SetDefault", "log/slog.Log", "log/slog.LogAttrs",
			"log/slog.Debug", "log/slog.Info", "log/slog.Warn", "log/slog.Error",
			"log/slog.DebugContext", "log/slog.InfoContext", "log/slog.WarnContext", "log/slog.ErrorContext",
		},
		imports: []string{"log"},
		strict:  true,
	}
	logrus = &rule{
		name:    "logrus",
		doc:     "nothing imports logrus",
		why:     "log through the injected *slog.Logger",
		covers:  func(*analysis.Pass) bool { return true },
		imports: []string{"github.com/sirupsen/logrus"},
		tests:   true,
		strict:  true,
	}
)
