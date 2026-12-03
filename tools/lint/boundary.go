package main

import (
	"go/types"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// boundary: the embedded library links other libraries' contracts only:
// AuthKit's auth and userinfo, User Intelligence's notify (customer notices;
// customer messages are helpers/message). Their runtimes belong to an
// opting-in host or the server.
var boundary = &analysis.Analyzer{
	Name:      "boundary",
	Doc:       "the embedded library links no AuthKit or User Intelligence runtime",
	FactTypes: []analysis.Fact{new(linksRuntime)},
	Run:       runBoundary,
}

// linksRuntime marks a package whose non-test code links a runtime package
// of Library, through Via.
type linksRuntime struct{ Library, Via string }

func (*linksRuntime) AFact() {}

func (f *linksRuntime) String() string { return "links " + f.Via }

const (
	authkit      = "github.com/open-rails/authkit"
	intelligence = "github.com/open-rails/user-intelligence"
)

// libraries are the modules the embedded library may link only the
// contracts of.
var libraries = []struct {
	name, module string
	contracts    []string
}{
	{"AuthKit", authkit, []string{authkit + "/auth", authkit + "/auth/authtest", authkit + "/userinfo", authkit + "/userinfo/userinfotest"}},
	{"User Intelligence", intelligence, []string{intelligence + "/notify", intelligence + "/notify/webhook"}},
}

// runtimeOf is the library whose runtime path is, or "".
func runtimeOf(path string) string {
	for _, l := range libraries {
		if (path == l.module || strings.HasPrefix(path, l.module+"/")) && !slices.Contains(l.contracts, path) {
			return l.name
		}
	}
	return ""
}

func runBoundary(pass *analysis.Pass) (any, error) {
	var links *linksRuntime
	for _, f := range pass.Files {
		if isTest(pass, f) {
			continue
		}
		for _, spec := range f.Imports {
			path, _ := strconv.Unquote(spec.Path.Value)
			link := linksRuntime{Library: runtimeOf(path), Via: path}
			if link.Library == "" {
				var fact linksRuntime
				if pkg := imported(pass, path); pkg == nil || !pass.ImportPackageFact(pkg, &fact) {
					continue
				}
				link = linksRuntime{Library: fact.Library, Via: path + " → " + fact.Via}
			}
			links = &link
			if library(pass) {
				pass.Reportf(spec.Pos(), "links the %s runtime (%s): the embedded library uses its contracts only", link.Library, link.Via)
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
