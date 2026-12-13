// Command lint is the repository's static analysis: OpenRails' own analyzers
// and go vet's, over every module with every build tag.
//
//	go -C tools run ./lint                  # everything
//	go -C tools run ./lint -clock ...       # only the named analyzers
//	go -C tools run ./lint -fix -testequal  # apply the named analyzers' fixes
//
// A finding a rule allows is excepted by //openrails:<rule> <reason> on its
// line.
package main

import (
	"errors"
	"fmt"
	"go/build/constraint"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/unitchecker"
)

var analyzers = []*analysis.Analyzer{
	adapterboundary, boundary, clock.analyzer(), connection.analyzer(), directive,
	logging.analyzer(), logrus.analyzer(), networkboundary, pull.analyzer(), session, subwrite, testequal, thinclient, eventually,
}

func main() {
	// go vet runs this binary as its -vettool: -V=full, -flags or a .cfg file.
	if slices.ContainsFunc(os.Args[1:], func(a string) bool {
		return a == "-flags" || strings.HasPrefix(a, "-V=") || strings.HasSuffix(a, ".cfg")
	}) {
		unitchecker.Main(analyzers...)
	}
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "lint:", err)
		os.Exit(1)
	}
}

func run(flags []string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	root, err := git("", "rev-parse", "--show-toplevel")
	if err != nil {
		return err
	}
	root = strings.TrimSpace(root)
	files, err := git(root, "ls-files", "-z", "*.go")
	if err != nil {
		return err
	}
	tags, err := buildTags(root, strings.Split(strings.TrimRight(files, "\x00"), "\x00"))
	if err != nil {
		return err
	}
	mods, err := git(root, "ls-files", "go.mod", "*/go.mod")
	if err != nil {
		return err
	}
	verb := "vet"
	if i := slices.Index(flags, "-fix"); i >= 0 {
		verb, flags = "fix", slices.Delete(slices.Clone(flags), i, i+1)
	}
	runs := [][]string{append(append([]string{verb, "-" + verb + "tool=" + self, "-tags=" + tags}, flags...), "./...")}
	if len(flags) == 0 && verb == "vet" {
		runs = append(runs, []string{"vet", "-tags=" + tags, "./..."})
	}
	var failed []string
	for _, mod := range strings.Fields(mods) {
		dir := filepath.Dir(mod)
		for _, args := range runs {
			cmd := exec.Command("go", args...)
			cmd.Dir = filepath.Join(root, dir)
			cmd.Env = append(os.Environ(), "GOWORK=off")
			if out, err := cmd.CombinedOutput(); err != nil {
				fmt.Fprintf(os.Stderr, "%s: go %s\n%s", dir, strings.Join(args[:2], " "), out)
				failed = append(failed, dir)
			}
		}
	}
	if failed != nil {
		return fmt.Errorf("findings in %s", strings.Join(slices.Compact(failed), ", "))
	}
	return nil
}

// buildTags is every tag a //go:build line names, so one run sees every
// file. A negated tag would hide files from that run, so none may be.
func buildTags(root string, files []string) (string, error) {
	var tags []string
	for _, file := range files {
		src, err := os.ReadFile(filepath.Join(root, file))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		for line := range strings.Lines(string(src)) {
			if strings.HasPrefix(line, "package ") {
				break
			}
			if !constraint.IsGoBuild(line) {
				continue
			}
			expr, err := constraint.Parse(line)
			if err != nil {
				return "", fmt.Errorf("%s: %w", file, err)
			}
			var walk func(constraint.Expr) error
			walk = func(e constraint.Expr) error {
				switch e := e.(type) {
				case *constraint.TagExpr:
					tags = append(tags, e.Tag)
				case *constraint.AndExpr:
					return errors.Join(walk(e.X), walk(e.Y))
				case *constraint.OrExpr:
					return errors.Join(walk(e.X), walk(e.Y))
				default:
					return fmt.Errorf("%s: a negated build constraint hides files from the tagged run", file)
				}
				return nil
			}
			if err := walk(expr); err != nil {
				return "", err
			}
		}
	}
	slices.Sort(tags)
	return strings.Join(slices.Compact(tags), ","), nil
}

func git(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) {
		err = fmt.Errorf("git %s: %s", args[0], exit.Stderr)
	}
	return string(out), err
}
