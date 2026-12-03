package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// The registry is the critical package's source. A t.Run whose name starts
// with a scenario id, t.Run("OR-J04-S12/what-it-proves", …), is that
// scenario, directly under its Test; its executables are the t.Run names
// beneath it, found by walking the Test's nesting through the package's
// functions. No other string names a scenario id.

var (
	leadingID  = regexp.MustCompile(`^(OR-J\d{2}-S\d{2,})(?:/|$)`)
	idAnywhere = regexp.MustCompile(`OR-J\d{2}-S\d{2,}`)
)

// executable is a test name a scenario runs under.
type executable struct {
	name string
	open bool // the name ends in a computed part: name is its prefix
}

func (e executable) covers(test string) bool {
	if e.open {
		return strings.HasPrefix(test, e.name)
	}
	return test == e.name || strings.HasPrefix(test, e.name+"/")
}

func (e executable) String() string {
	if e.open {
		return e.name + "…"
	}
	return e.name
}

func journey(id string) string { return id[3:6] }

// source is the critical package's test files by name.
type source map[string][]byte

// readSource reads the checkout's critical/*_test.go.
func readSource() (source, error) {
	paths, err := filepath.Glob("critical/*_test.go")
	if err != nil {
		return nil, err
	}
	src := source{}
	for _, p := range paths {
		if src[filepath.Base(p)], err = os.ReadFile(p); err != nil {
			return nil, err
		}
	}
	return src, nil
}

// sourceAt reads critical/*_test.go at a git revision.
func sourceAt(rev string) (source, error) {
	listed, err := git("ls-tree", "-z", "--name-only", rev, "critical/")
	if err != nil {
		return nil, err
	}
	var names []string
	for _, p := range strings.Split(string(listed), "\x00") {
		if strings.HasSuffix(p, "_test.go") {
			names = append(names, p)
		}
	}
	cmd := exec.Command("git", "cat-file", "--batch")
	var in bytes.Buffer
	for _, p := range names {
		fmt.Fprintf(&in, "%s:%s\n", rev, p)
	}
	cmd.Stdin, cmd.Stderr = &in, os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git cat-file: %w", err)
	}
	src, r := source{}, bufio.NewReader(bytes.NewReader(out))
	for _, p := range names {
		var oid, kind string
		var size int
		if _, err := fmt.Fscanf(r, "%s %s %d\n", &oid, &kind, &size); err != nil || kind != "blob" {
			return nil, fmt.Errorf("git cat-file %s:%s: %v", rev, p, err)
		}
		body := make([]byte, size+1)
		if _, err := io.ReadFull(r, body); err != nil {
			return nil, err
		}
		src[filepath.Base(p)] = body[:size]
	}
	return src, nil
}

func git(args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return out, nil
}

// testPackage is the files go test -tags=integration compiles, parsed.
type testPackage struct {
	fset  *token.FileSet
	files []*ast.File
	funcs map[string]*ast.FuncDecl
}

func parse(src source) (*testPackage, error) {
	ctx := build.Default
	ctx.BuildTags = []string{"integration"}
	ctx.OpenFile = func(path string) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(src[filepath.Base(path)])), nil
	}
	p := &testPackage{fset: token.NewFileSet(), funcs: map[string]*ast.FuncDecl{}}
	for _, name := range sortedKeys(src) {
		if ok, err := ctx.MatchFile("critical", name); err != nil || !ok {
			if err != nil {
				return nil, err
			}
			continue
		}
		f, err := parser.ParseFile(p.fset, "critical/"+name, src[name], parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		p.files = append(p.files, f)
		for _, d := range f.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Body != nil {
				p.funcs[fn.Name.Name] = fn
			}
		}
	}
	return p, nil
}

// sites is every scenario's t.Run call sites, reached or not.
func (p *testPackage) sites() map[string][]*ast.BasicLit {
	out := map[string][]*ast.BasicLit{}
	for _, f := range p.files {
		ast.Inspect(f, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok && p.runBody(call) != nil {
				if lit, text, _ := runName(call.Args[0]); lit != nil {
					if m := leadingID.FindStringSubmatch(text); m != nil {
						out[m[1]] = append(out[m[1]], lit)
					}
				}
			}
			return true
		})
	}
	return out
}

// scan is the suite the source runs: every scenario with its executables,
// and every top-level test with its scenarios. It refuses a scenario at two
// call sites, one no Test reaches or nested below another test, and a
// scenario id anywhere but at the start of a t.Run name.
func scan(src source) (*suite, error) {
	p, err := parse(src)
	if err != nil {
		return nil, err
	}
	s := &suite{scenarios: map[string][]executable{}, tests: map[string]int{}}
	var problems []string
	sites := p.sites()
	named := map[*ast.BasicLit]bool{}
	for id, lits := range sites {
		for _, lit := range lits {
			named[lit] = true
		}
		if len(lits) > 1 {
			var at []string
			for _, lit := range lits {
				at = append(at, p.fset.Position(lit.Pos()).String())
			}
			problems = append(problems, fmt.Sprintf("%s is at %d call sites: %s", id, len(lits), strings.Join(at, ", ")))
		}
	}
	for _, f := range p.files {
		ast.Inspect(f, func(n ast.Node) bool {
			if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING && !named[lit] && idAnywhere.MatchString(lit.Value) {
				problems = append(problems, fmt.Sprintf("%s: a scenario id outside the start of a t.Run name: %s", p.fset.Position(lit.Pos()), lit.Value))
			}
			return true
		})
	}
	w := &walker{p: p, s: s, reached: map[*ast.BasicLit]bool{}, active: map[*ast.FuncDecl]bool{}}
	for _, name := range sortedKeys(p.funcs) {
		if fn := p.funcs[name]; isTest(fn) {
			w.ids = map[string]bool{}
			w.walk(frame{name: name}, fn.Body)
			s.tests[name] = len(w.ids)
		}
	}
	for id, lits := range sites {
		for _, lit := range lits {
			if !w.reached[lit] {
				problems = append(problems, fmt.Sprintf("%s: %s runs under no Test", p.fset.Position(lit.Pos()), id))
			}
		}
	}
	problems = append(problems, w.problems...)
	for id, exes := range s.scenarios {
		seen := map[executable]bool{}
		for _, e := range exes {
			if seen[e] {
				problems = append(problems, fmt.Sprintf("%s runs twice as %s", id, e))
			}
			seen[e] = true
		}
	}
	if problems != nil {
		slices.Sort(problems)
		return s, errors.New("critical scenarios:\n" + strings.Join(problems, "\n"))
	}
	return s, nil
}

func isTest(fn *ast.FuncDecl) bool {
	return strings.HasPrefix(fn.Name.Name, "Test") && takesT(fn.Type)
}

// takesT reports a func(*testing.T).
func takesT(ft *ast.FuncType) bool {
	if ft.Params == nil || len(ft.Params.List) != 1 || len(ft.Params.List[0].Names) > 1 {
		return false
	}
	star, ok := ft.Params.List[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	sel, ok := star.X.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == "testing" && sel.Sel.Name == "T"
}

// runBody is the body t.Run(name, f) runs: f a func(*testing.T) literal or
// package function.
func (p *testPackage) runBody(call *ast.CallExpr) *ast.BlockStmt {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Run" || len(call.Args) != 2 {
		return nil
	}
	switch f := call.Args[1].(type) {
	case *ast.FuncLit:
		if takesT(f.Type) {
			return f.Body
		}
	case *ast.Ident:
		if fn := p.funcs[f.Name]; fn != nil && takesT(fn.Type) {
			return fn.Body
		}
	}
	return nil
}

// runName is a t.Run name's leading literal, as go test names it, and
// whether that literal is the whole name.
func runName(e ast.Expr) (*ast.BasicLit, string, bool) {
	switch e := e.(type) {
	case *ast.ParenExpr:
		return runName(e.X)
	case *ast.BasicLit:
		if s, err := strconv.Unquote(e.Value); e.Kind == token.STRING && err == nil {
			return e, rewrite(s), true
		}
	case *ast.BinaryExpr:
		if lit, s, exact := runName(e.X); e.Op == token.ADD && lit != nil {
			if !exact {
				return lit, s, false
			}
			if l, t, whole := runName(e.Y); l != nil {
				return lit, s + t, whole
			}
			return lit, s, false
		}
	case *ast.CallExpr:
		if sel, ok := e.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Sprintf" && len(e.Args) > 0 {
			if lit, s, exact := runName(e.Args[0]); lit != nil && exact {
				if i := strings.IndexByte(s, '%'); i >= 0 {
					return lit, s[:i], false
				}
				return lit, s, len(e.Args) == 1
			}
		}
	}
	return nil, "", false
}

// rewrite is testing's subtest name: spaces become underscores and
// unprintable runes their escapes.
func rewrite(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case unicode.IsSpace(r):
			b.WriteByte('_')
		case !strconv.IsPrint(r):
			q := strconv.QuoteRune(r)
			b.WriteString(q[1 : len(q)-1])
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// frame is a point in a Test's t.Run nesting.
type frame struct {
	name     string // the static name so far
	open     bool   // a computed part above: name is only a prefix
	loop     bool   // in a loop of this level: a t.Run here repeats as name#01…
	depth    int    // levels below the Test
	scenario string // the scenario this frame runs in
}

type walker struct {
	p        *testPackage
	s        *suite
	ids      map[string]bool // the current Test's scenarios
	reached  map[*ast.BasicLit]bool
	active   map[*ast.FuncDecl]bool
	problems []string
}

// walk follows n's t.Run calls and the package functions it calls.
func (w *walker) walk(f frame, n ast.Node) {
	ast.Inspect(n, func(n ast.Node) bool {
		var parts []ast.Node
		var body *ast.BlockStmt
		switch n := n.(type) {
		case *ast.ForStmt:
			parts, body = []ast.Node{n.Init, n.Cond, n.Post}, n.Body
		case *ast.RangeStmt:
			parts, body = []ast.Node{n.X}, n.Body
		}
		if body != nil {
			for _, part := range parts {
				if part != nil {
					w.walk(f, part)
				}
			}
			in := f
			in.loop = true
			w.walk(in, body)
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if body := w.p.runBody(call); body != nil {
			w.run(f, call.Args[0], body)
			return false
		}
		if id, ok := call.Fun.(*ast.Ident); ok {
			if fn := w.p.funcs[id.Name]; fn != nil && !isTest(fn) && !w.active[fn] {
				w.active[fn] = true
				w.walk(f, fn.Body)
				delete(w.active, fn)
			}
		}
		return true
	})
}

func (w *walker) run(f frame, name ast.Expr, body *ast.BlockStmt) {
	lit, text, exact := runName(name)
	child := frame{name: f.name + "/" + text, open: f.open || !exact || f.loop, depth: f.depth + 1, scenario: f.scenario}
	if m := leadingID.FindStringSubmatch(text); lit != nil && m != nil {
		w.reached[lit] = true
		if f.depth != 0 {
			w.problems = append(w.problems, fmt.Sprintf("%s: %s runs below another test (%s), not directly under its Test", w.p.fset.Position(lit.Pos()), m[1], f.name))
		}
		child.scenario = m[1]
		w.ids[m[1]] = true
		w.s.scenarios[m[1]] = append(w.s.scenarios[m[1]], executable{name: child.name, open: child.open})
	} else if f.scenario != "" && !child.open {
		w.s.scenarios[f.scenario] = append(w.s.scenarios[f.scenario], executable{name: child.name})
	}
	w.walk(child, body)
}

// next is the journey's next scenario id: one past the highest any origin
// branch or the checkout names, so two branches never take the same one.
func next(journey string) (string, error) {
	if _, err := git("fetch", "--quiet", "origin"); err != nil {
		return "", err
	}
	refs, err := git("for-each-ref", "--format=%(refname)", "refs/remotes/origin/")
	if err != nil {
		return "", err
	}
	id := regexp.MustCompile(`OR-` + journey + `-S([0-9]{2,})`) // git grep -E is POSIX: no \d
	var named [][]byte
	if branches := strings.Fields(string(refs)); len(branches) > 0 {
		args := append([]string{"grep", "-h", "-o", "-E", id.String()}, branches...)
		cmd := exec.Command("git", append(args, "--", ":(glob)critical/*_test.go")...)
		out, err := cmd.Output()
		var exit *exec.ExitError
		if err != nil && !(errors.As(err, &exit) && exit.ExitCode() == 1) { // 1: no match
			return "", fmt.Errorf("git grep: %w", err)
		}
		named = append(named, out)
	}
	src, err := readSource()
	if err != nil {
		return "", err
	}
	for _, b := range src {
		named = append(named, b)
	}
	highest := 0
	for _, b := range named {
		for _, m := range id.FindAllSubmatch(b, -1) {
			n, _ := strconv.Atoi(string(m[1]))
			highest = max(highest, n)
		}
	}
	return fmt.Sprintf("OR-%s-S%02d", journey, highest+1), nil
}

// scenarios is the checkout's scenario ids, or with a base revision those
// the checkout adds (+id) and removes (-id). An id is any string literal's,
// so a revision the scan would refuse (a table of ids) still reads.
func scenarios(base string) ([]string, error) {
	ids := func(src source, err error) (map[string]bool, error) {
		if err != nil {
			return nil, err
		}
		p, err := parse(src)
		if err != nil {
			return nil, err
		}
		set := map[string]bool{}
		for _, f := range p.files {
			ast.Inspect(f, func(n ast.Node) bool {
				if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING {
					for _, id := range idAnywhere.FindAllString(lit.Value, -1) {
						set[id] = true
					}
				}
				return true
			})
		}
		return set, nil
	}
	now, err := ids(readSource())
	if err != nil {
		return nil, err
	}
	if base == "" {
		return sortedIDs(now), nil
	}
	was, err := ids(sourceAt(base))
	if err != nil {
		return nil, err
	}
	all := map[string]bool{}
	for id := range now {
		all[id] = true
	}
	for id := range was {
		all[id] = true
	}
	var out []string
	for _, id := range sortedIDs(all) {
		if now[id] && !was[id] {
			out = append(out, "+"+id)
		} else if was[id] && !now[id] {
			out = append(out, "-"+id)
		}
	}
	return out, nil
}

// sortedIDs orders scenario ids by journey, then number.
func sortedIDs(set map[string]bool) []string {
	key := func(id string) (string, int) {
		n, _ := strconv.Atoi(id[strings.LastIndexByte(id, 'S')+1:])
		return journey(id), n
	}
	return slices.SortedFunc(func(yield func(string) bool) {
		for id := range set {
			if !yield(id) {
				return
			}
		}
	}, func(a, b string) int {
		ja, na := key(a)
		jb, nb := key(b)
		if c := strings.Compare(ja, jb); c != 0 {
			return c
		}
		return na - nb
	})
}
