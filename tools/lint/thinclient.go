package main

import (
	"go/types"
	"strconv"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// thinclient enforces that the root thin-client package
// (github.com/open-rails/openrails) never imports heavy server, database,
// queue, router, custody, auth, telemetry, or Redis dependencies in non-test
// code, directly or transitively. Full in-process engine dependencies belong
// in github.com/open-rails/openrails/embedded.
//
// This rule is strict: no //openrails: exception is accepted.
var thinclient = &analysis.Analyzer{
	Name:      "thinclient",
	Doc:       "the root thin-client package links no server, database, queue, router, custody, auth, telemetry, or Redis dependencies",
	FactTypes: []analysis.Fact{new(linksHeavy)},
	Run:       runThinClient,
}

type linksHeavy struct{ Dep, Via string }

func (*linksHeavy) AFact() {}

func (f *linksHeavy) String() string { return "links heavy dep " + f.Via }

// heavyDepPrefixes are package path prefixes forbidden from non-test transitive
// dependencies of github.com/open-rails/openrails.
var heavyDepPrefixes = []struct {
	name, prefix string
}{
	{"pgx", "github.com/jackc/pgx"},
	{"clickhouse-go", "github.com/ClickHouse/clickhouse-go"},
	{"river", "github.com/riverqueue/river"},
	{"river", "github.com/open-rails/helpers/river"},
	{"river", repo + "/internal/river"},
	{"gin-gonic", "github.com/gin-gonic/gin"},
	{"hashicorp/vault", "github.com/hashicorp/vault"},
	{"solana-go", "github.com/gagliardetto/solana-go"},
	{"gagliardetto", "github.com/gagliardetto"},
	{"migratekit", "github.com/open-rails/migratekit"},
	{"authkit", "github.com/open-rails/authkit"},
	{"clockwork", "github.com/jonboulle/clockwork"},
	{"opentelemetry", "go.opentelemetry.io/otel"},
	{"validator", "github.com/go-playground/validator"},
	{"go-redis", "github.com/redis/go-redis"},
	{"embedded", repo + "/embedded"},
	{"internal/engine", repo + "/internal/engine"},
	{"internal/service", repo + "/internal/service"},
	{"internal/db", repo + "/internal/db"},
}

func heavyDepOf(path string) string {
	for _, h := range heavyDepPrefixes {
		if path == h.prefix || strings.HasPrefix(path, h.prefix+"/") {
			return h.name
		}
	}
	return ""
}

// findTransitiveHeavy walks pkg's transitive imports (covering third-party
// packages whose analysis facts are not exported) and returns the first heavy
// dependency name and import chain found.
func findTransitiveHeavy(pkg *types.Package, seen map[*types.Package]bool) (string, string) {
	if pkg == nil || seen[pkg] {
		return "", ""
	}
	seen[pkg] = true
	if name := heavyDepOf(pkg.Path()); name != "" {
		return name, pkg.Path()
	}
	for _, imp := range pkg.Imports() {
		if name, via := findTransitiveHeavy(imp, seen); name != "" {
			return name, pkg.Path() + " → " + via
		}
	}
	return "", ""
}

func runThinClient(pass *analysis.Pass) (any, error) {
	var links *linksHeavy
	isRoot := pass.Pkg.Path() == repo
	for _, f := range pass.Files {
		if isTest(pass, f) {
			continue
		}
		for _, spec := range f.Imports {
			path, _ := strconv.Unquote(spec.Path.Value)
			link := linksHeavy{Dep: heavyDepOf(path), Via: path}
			if link.Dep == "" {
				pkg := imported(pass, path)
				var fact linksHeavy
				switch {
				case pkg != nil && pass.ImportPackageFact(pkg, &fact):
					link = linksHeavy{Dep: fact.Dep, Via: path + " → " + fact.Via}
				case pkg != nil:
					if dep, via := findTransitiveHeavy(pkg, map[*types.Package]bool{}); dep != "" {
						link = linksHeavy{Dep: dep, Via: via}
					}
				}
			}
			if link.Dep == "" {
				continue
			}
			links = &link
			if isRoot {
				pass.Reportf(spec.Pos(), "root thin-client links forbidden dependency %s (%s): keep server/DB/runtime deps in embedded/", link.Dep, link.Via)
			}
		}
	}
	if links != nil && pass.Pkg.Name() != "main" {
		pass.ExportPackageFact(links)
	}
	return nil, nil
}
