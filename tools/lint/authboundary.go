package main

import (
	"go/types"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// authboundary: the embedded library links AuthKit's auth and userinfo
// contracts only; its runtime belongs to an opting-in host or the server.
var authboundary = &analysis.Analyzer{
	Name:      "authboundary",
	Doc:       "the embedded library links no AuthKit runtime package",
	FactTypes: []analysis.Fact{new(linksAuthKit)},
	Run:       runAuthBoundary,
}

// linksAuthKit marks a package whose non-test code links an AuthKit runtime
// package, through Via.
type linksAuthKit struct{ Via string }

func (*linksAuthKit) AFact() {}

func (f *linksAuthKit) String() string { return "links " + f.Via }

const authkit = "github.com/open-rails/authkit"

var contracts = []string{authkit + "/auth", authkit + "/auth/authtest", authkit + "/userinfo", authkit + "/userinfo/userinfotest"}

func runAuthBoundary(pass *analysis.Pass) (any, error) {
	var links *linksAuthKit
	for _, f := range pass.Files {
		if isTest(pass, f) {
			continue
		}
		for _, spec := range f.Imports {
			path, _ := strconv.Unquote(spec.Path.Value)
			via := ""
			if (path == authkit || strings.HasPrefix(path, authkit+"/")) && !slices.Contains(contracts, path) {
				via = path
			} else if pkg := imported(pass, path); pkg != nil {
				var fact linksAuthKit
				if pass.ImportPackageFact(pkg, &fact) {
					via = path + " → " + fact.Via
				}
			}
			if via == "" {
				continue
			}
			links = &linksAuthKit{Via: via}
			if library(pass) {
				pass.Reportf(spec.Pos(), "links the AuthKit runtime (%s): the embedded library uses AuthKit's auth and userinfo contracts only", via)
			}
		}
	}
	if links != nil && pass.Pkg.Name() != "main" {
		pass.ExportPackageFact(links)
	}
	return nil, nil
}

func imported(pass *analysis.Pass, path string) *types.Package {
	i := slices.IndexFunc(pass.Pkg.Imports(), func(p *types.Package) bool { return p.Path() == path })
	if i < 0 {
		return nil
	}
	return pass.Pkg.Imports()[i]
}
