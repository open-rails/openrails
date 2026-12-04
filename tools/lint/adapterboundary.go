package main

import (
	"strconv"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// adapterboundary enforces that concrete rail and custodian adapters under
// internal/rails/<concrete> and internal/custodians/<concrete> are imported
// only by the composition roots (internal/app, internal/merchantbootstrap),
// critical integration suites, tests, and the adapter package itself. Core
// internal/rails and internal/custodians remain freely importable everywhere.
// This rule is strict: no //openrails: exception is accepted.
var adapterboundary = &analysis.Analyzer{
	Name: "adapterboundary",
	Doc:  "concrete rail and custodian adapters are imported only by composition roots, critical, tests, or the adapter itself",
	Run:  runAdapterBoundary,
}

func runAdapterBoundary(pass *analysis.Pass) (any, error) {
	if strings.HasSuffix(pass.Pkg.Path(), ".test") || under(pass, "internal/app", "internal/merchantbootstrap", "critical") {
		return nil, nil
	}
	pkg := strings.TrimSuffix(pass.Pkg.Path(), "_test")
	for _, f := range pass.Files {
		if isTest(pass, f) {
			continue
		}
		for _, spec := range f.Imports {
			path, _ := strconv.Unquote(spec.Path.Value)
			root := concreteAdapterRoot(path)
			if root == "" {
				continue
			}
			if pkg == root || strings.HasPrefix(pkg, root+"/") {
				continue
			}
			pass.Reportf(spec.Pos(), "imports concrete adapter %s: dispatch through internal/rails or internal/custodians capabilities instead", path)
		}
	}
	return nil, nil
}

// concreteAdapterRoot returns the root package path of a concrete rail or
// custodian adapter (repo/internal/rails/<name> or
// repo/internal/custodians/<name>), or "" for core internal/rails,
// internal/custodians, or any other import path.
func concreteAdapterRoot(path string) string {
	for _, prefix := range []string{repo + "/internal/rails/", repo + "/internal/custodians/"} {
		rest, ok := strings.CutPrefix(path, prefix)
		if !ok || rest == "" {
			continue
		}
		name, _, _ := strings.Cut(rest, "/")
		if name == "" {
			continue
		}
		return prefix + name
	}
	return ""
}
