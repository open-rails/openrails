// Command ci holds the checks CI runs that are not builds or tests:
//
//	go -C tools run ./ci source REPOSITORY HEAD_REPOSITORY HEAD_REF
//	go -C tools run ./ci gate     (RESULTS and the event in the environment)
//	go -C tools run ./ci chart    (helm and trivy on PATH)
//
// source admits a pull request into master only from the open release
// candidate, named for the version it becomes (rc/X.Y.Z), or from
// tools/release (chore/release-vX.Y.Z), both in this repository. gate is
// the CI Gate. chart audits the Helm chart as a release renders it.
package main

import (
	"fmt"
	"os"
	"regexp"
)

const version = `(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)`

var (
	candidate = regexp.MustCompile(`^rc/` + version + `$`)
	release   = regexp.MustCompile(`^chore/release-v` + version + `(-[0-9A-Za-z.-]+)?$`)
)

func main() {
	if len(os.Args) == 2 && (os.Args[1] == "gate" || os.Args[1] == "chart") {
		run := map[string]func() error{"gate": runGate, "chart": chart}[os.Args[1]]
		if err := run(); err != nil {
			fmt.Fprintln(os.Stderr, os.Args[1]+":", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) == 5 && os.Args[1] == "source" {
		if err := source(os.Args[2], os.Args[3], os.Args[4]); err != nil {
			fmt.Fprintf(os.Stderr, "::error::master refuses this pull request: %v. Retarget it to the open release candidate named in OPEN.md; master takes only that RC and tools/release.\n", err)
			os.Exit(1)
		}
		fmt.Printf("Source branch %s may merge into master.\n", os.Args[4])
		return
	}
	fmt.Fprintln(os.Stderr, "usage: go -C tools run ./ci source REPOSITORY HEAD_REPOSITORY HEAD_REF | gate | chart")
	os.Exit(2)
}

func source(repository, headRepository, headRef string) error {
	switch {
	case headRepository != repository:
		return fmt.Errorf("%s:%s is a fork branch", headRepository, headRef)
	case !candidate.MatchString(headRef) && !release.MatchString(headRef):
		return fmt.Errorf("%s is neither rc/X.Y.Z nor chore/release-vX.Y.Z", headRef)
	}
	return nil
}
