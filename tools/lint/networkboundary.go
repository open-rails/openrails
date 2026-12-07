package main

import (
	"strconv"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// networkboundary enforces the two-way isolation boundary between OpenRails'
// strictly merchant-firewalled internal/modules packages and the opt-in
// deployment-global network package tree:
//
//  1. internal/modules/... must never import github.com/open-rails/openrails/network
//     or any subpackage under network/ (neither directly nor transitively).
//  2. network and network/... must never import github.com/open-rails/openrails/internal/modules
//     or any subpackage under internal/modules/.
//
// This rule is strict: no //openrails: exception is accepted.
var networkboundary = &analysis.Analyzer{
	Name:      "networkboundary",
	Doc:       "internal/modules never imports network and network never imports internal/modules",
	FactTypes: []analysis.Fact{new(linksNetwork)},
	Run:       runNetworkBoundary,
}

type linksNetwork struct{ Via string }

func (*linksNetwork) AFact() {}

func (f *linksNetwork) String() string { return "links network via " + f.Via }

func isNetworkPath(path string) bool {
	return path == repo+"/network" || strings.HasPrefix(path, repo+"/network/")
}

func isInternalModulesPath(path string) bool {
	return path == repo+"/internal/modules" || strings.HasPrefix(path, repo+"/internal/modules/")
}

func runNetworkBoundary(pass *analysis.Pass) (any, error) {
	if strings.HasSuffix(pass.Pkg.Path(), ".test") {
		return nil, nil
	}
	inModules := under(pass, "internal/modules")
	inNetwork := under(pass, "network")

	var transitive *linksNetwork
	for _, f := range pass.Files {
		if isTest(pass, f) {
			continue
		}
		for _, spec := range f.Imports {
			path, _ := strconv.Unquote(spec.Path.Value)
			if inNetwork && isInternalModulesPath(path) {
				pass.Reportf(spec.Pos(), "imports %s: network must never import internal/modules", path)
				continue
			}
			var via string
			if isNetworkPath(path) {
				via = path
			} else if pkg := imported(pass, path); pkg != nil {
				var fact linksNetwork
				if pass.ImportPackageFact(pkg, &fact) {
					via = path + " → " + fact.Via
				}
			}
			if via != "" {
				transitive = &linksNetwork{Via: via}
				if inModules {
					pass.Reportf(spec.Pos(), "imports %s: internal/modules must never import network (%s)", path, via)
				}
			}
		}
	}
	if transitive != nil && !inNetwork && pass.Pkg.Name() != "main" {
		pass.ExportPackageFact(transitive)
	}
	return nil, nil
}
