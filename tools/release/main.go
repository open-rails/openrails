// Command release releases the root and server modules in lockstep. Master takes only commits whose checks passed, so a release is
// two steps:
//
//	go -C tools run ./release prepare vX.Y.Z [rc/X.Y.Z]   opens the release PR
//	go -C tools run ./release publish vX.Y.Z [note]       once that PR is green
//
// prepare pins every module requiring the root or server to vX.Y.Z (replaces
// keep in-repository builds on local source), on origin/master or on the open
// release candidate so one full run qualifies the candidate and its release,
// commits that to chore/release-vX.Y.Z and opens its PR into master. publish
// fast-forwards master to the green PR head and pushes it with the signed,
// annotated vX.Y.Z and server/vX.Y.Z tags at once, so a tag is always a master
// commit. The vX.Y.Z tag runs release.yaml and
// docker-publish.yaml.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/mod/modfile"
)

const usage = "usage: go -C tools run ./release prepare vX.Y.Z [rc/X.Y.Z] | publish vX.Y.Z [note]"

var (
	version = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?$`)
	pinned  = []string{"github.com/open-rails/openrails", "github.com/open-rails/openrails/server"}
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "release:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) < 2 || len(args) > 3 || !version.MatchString(args[1]) {
		return errors.New(usage)
	}
	step, v, extra := args[0], args[1], ""
	if len(args) == 3 {
		extra = args[2]
	}
	top, err := out("", "git", "rev-parse", "--show-toplevel")
	if err != nil {
		return err
	}
	if err := os.Chdir(top); err != nil {
		return err
	}
	os.Setenv("GOWORK", "off")
	if err := cmd("", "git", "fetch", "--quiet", "origin", "master", "--tags"); err != nil {
		return err
	}
	tags := []string{v, "server/" + v}
	for _, tag := range tags {
		if cmd("", "git", "rev-parse", "--quiet", "--verify", "refs/tags/"+tag) == nil {
			return fmt.Errorf("%s already exists", tag)
		}
	}
	// master takes this head and rc/X.Y.Z only (the Source branch check).
	branch := "chore/release-" + v
	switch step {
	case "prepare":
		return prepare(v, branch, extra)
	case "publish":
		return publish(v, branch, extra, tags)
	}
	return errors.New(usage)
}

func prepare(v, branch, base string) error {
	if base == "" {
		base = "master"
	}
	// A candidate is named for the version it becomes.
	if base != "master" && base != "rc/"+strings.TrimPrefix(v, "v") {
		return fmt.Errorf("the base is master or rc/%s; %s", strings.TrimPrefix(v, "v"), usage)
	}
	if err := cmd("", "git", "fetch", "--quiet", "origin", base); err != nil {
		return err
	}
	if cmd("", "git", "merge-base", "--is-ancestor", "origin/master", "origin/"+base) != nil {
		return fmt.Errorf("%s is behind origin/master; update it first", base)
	}
	signer, err := releaseSigner("")
	if err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	work := filepath.Join(home, "worktrees", "openrails", "release-"+v)
	if _, err := os.Stat(work); err == nil {
		return fmt.Errorf("%s already exists; resume its owned release work", work)
	}
	if err := allocate(work, branch, base, signer.owner); err != nil {
		return err
	}
	// Every module that requires the root or the server gets v, or its
	// requirements fall behind the server's and go asks for go mod tidy.
	manifests, err := out(work, "git", "ls-files", "*/go.mod")
	if err != nil {
		return err
	}
	var dirs []string
	for _, manifest := range strings.Fields(manifests) {
		dir := filepath.Join(work, filepath.Dir(manifest))
		raw, err := os.ReadFile(filepath.Join(dir, "go.mod"))
		if err != nil {
			return err
		}
		mod, err := modfile.ParseLax(manifest, raw, nil)
		if err != nil {
			return err
		}
		var pins []string
		for _, r := range mod.Require {
			if slices.Contains(pinned, r.Mod.Path) {
				pins = append(pins, "-require="+r.Mod.Path+"@"+v)
			}
		}
		if pins == nil {
			continue
		}
		if err := cmd(dir, "go", append([]string{"mod", "edit"}, pins...)...); err != nil {
			return err
		}
		dirs = append(dirs, dir)
	}
	for _, dir := range dirs {
		if err := cmd(dir, "go", "build", "-o", os.DevNull, "./..."); err != nil {
			return err
		}
		if err := cmd(dir, "go", "list", "-mod=readonly", "-tags", "integration", "-test", "-deps", "./..."); err != nil {
			return err
		}
	}
	if err := signer.commit(work, "Release "+v+": pin every module requiring the root or server to the paired root"); err != nil {
		return err
	}
	if err := cmd(work, "git", "push", "--quiet", "origin", "HEAD:refs/heads/"+branch); err != nil {
		return err
	}
	return cmd("", "gh", "pr", "create", "--base", "master", "--head", branch, "--title", "Release "+v,
		"--body", "Pins every module requiring the root or server to the paired root. When its checks pass: `go -C tools run ./release publish "+v+"`.")
}

// allocate adds the release worktree on origin/base, without tracking (which
// git would write to the shared config), and records its owner's receipt.
func allocate(work, branch, base, owner string) error {
	if err := cmd("", "git", "worktree", "add", "--quiet", "--no-track", "-b", branch, work, "origin/"+base); err != nil {
		return err
	}
	admin, err := out(work, "git", "rev-parse", "--absolute-git-dir")
	if err != nil {
		return err
	}
	baseSHA, err := out("", "git", "rev-parse", "origin/"+base)
	if err != nil {
		return err
	}
	receipt, _ := json.MarshalIndent(map[string]string{
		"owner": owner, "purpose": "Prepare the paired OpenRails release",
		"branch": branch, "base": baseSHA, "worktree": work,
	}, "", "  ")
	return os.WriteFile(filepath.Join(admin, "OWNER.json"), append(receipt, '\n'), 0o644)
}

func publish(v, branch, note string, tags []string) error {
	if err := cmd("", "git", "fetch", "--quiet", "origin", branch); err != nil {
		return err
	}
	head, err := out("", "git", "rev-parse", "origin/"+branch)
	if err != nil {
		return err
	}
	if cmd("", "git", "merge-base", "--is-ancestor", "origin/master", head) != nil {
		return fmt.Errorf("%s is not ahead of origin/master; prepare it again", branch)
	}
	state, err := out("", "gh", "pr", "view", branch, "--json", "headRefOid,mergeStateStatus", "-q", `.headRefOid + " " + .mergeStateStatus`)
	if err != nil {
		return err
	}
	if state != head+" CLEAN" {
		return fmt.Errorf("the %s PR is not green at %s (%s)", branch, head, state)
	}
	if _, err := releaser(""); err != nil {
		return err
	}
	message := v
	if note != "" {
		message += ": " + note
	}
	tagRefs, err := createSignedTags(cmd, v, message, head, tags)
	if err != nil {
		return err
	}
	refs := append([]string{head + ":refs/heads/master"}, tagRefs...)
	if err := cmd("", "git", append([]string{"push", "--atomic", "origin"}, refs...)...); err != nil {
		_ = cmd("", "git", append([]string{"tag", "-d"}, tags...)...)
		return errors.New("push refused; tags removed locally")
	}
	// The release branch and worktree stay, with their qualification receipts.
	fmt.Printf("release: %s at %s\n", strings.Join(tags, ", "), head[:9])
	return nil
}

// releaser is the operator's own configured git identity, "Name <email>",
// which signs the release commit and tags; the tool never writes git config.
func releaser(dir string) (string, error) {
	var ident string
	for _, name := range []string{"GIT_AUTHOR_IDENT", "GIT_COMMITTER_IDENT"} {
		value, err := out(dir, "git", "-c", "user.useConfigOnly=true", "var", name)
		if err != nil {
			return "", fmt.Errorf("set your git user.name and user.email (the identity your signing key carries) before releasing: %w", err)
		}
		ident = value
	}
	return ident[:strings.LastIndexByte(ident, '>')+1], nil
}

type commitSigner struct {
	author, owner string
	options       []string
}

// releaseSigner captures the caller's identity and settings before Git
// switches to the release branch and reevaluates its conditional includes.
func releaseSigner(dir string) (commitSigner, error) {
	owner, err := releaser(dir)
	if err != nil {
		return commitSigner{}, err
	}
	author, err := out(dir, "git", "-c", "user.useConfigOnly=true", "var", "GIT_AUTHOR_IDENT")
	if err != nil {
		return commitSigner{}, err
	}
	author = author[:strings.LastIndexByte(author, '>')+1]
	name, email, _ := strings.Cut(owner, " <")
	signer := commitSigner{author: author, owner: owner, options: []string{
		"-c", "committer.name=" + name, "-c", "committer.email=" + strings.TrimSuffix(email, ">"),
		"-c", "gpg.format=openpgp", "-c", "user.signingkey=" + owner,
		"-c", "gpg.program=gpg", "-c", "gpg.x509.program=gpgsm", "-c", "gpg.ssh.program=ssh-keygen",
		"-c", "gpg.ssh.defaultKeyCommand=",
	}}
	settings, err := out(dir, "git", "config", "--null", "--get-regexp", "^(user[.]signingkey|gpg[.](format|program|(openpgp|x509|ssh)[.]program|ssh[.]defaultkeycommand))$")
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 {
			return commitSigner{}, fmt.Errorf("read release signing configuration: %w", err)
		}
	}
	values := strings.Split(strings.TrimSuffix(settings, "\x00"), "\x00")
	format, hasKey := "openpgp", false
	for _, value := range values {
		key, value, ok := strings.Cut(value, "\n")
		if !ok {
			continue
		}
		switch key {
		case "gpg.format":
			format = value
		case "user.signingkey":
			hasKey = value != ""
		}
		signer.options = append(signer.options, "-c", key+"="+value)
	}
	if format == "ssh" && !hasKey {
		signer.options = append(signer.options, "-c", "user.signingkey=")
	}
	return signer, nil
}

func (s commitSigner) commit(dir, message string) error {
	return cmd(dir, "git", append(s.options, "commit", "--quiet", "-S", "--author", s.author, "-am", message)...)
}

func createSignedTags(runCmd func(dir, name string, args ...string) error, v, message, head string, tags []string) ([]string, error) {
	created := make([]string, 0, len(tags))
	refs := make([]string, 0, len(tags))
	for _, tag := range tags {
		if err := runCmd("", "git", "tag", "-s", "-a", tag, "-m", strings.Replace(tag, v, message, 1), head); err != nil {
			if len(created) > 0 {
				_ = runCmd("", "git", append([]string{"tag", "-d"}, created...)...)
			}
			return nil, err
		}
		created = append(created, tag)
		refs = append(refs, "refs/tags/"+tag)
	}
	return refs, nil
}

func cmd(dir, name string, args ...string) error {
	c := exec.Command(name, args...)
	c.Dir, c.Stdout, c.Stderr = dir, os.Stdout, os.Stderr
	return c.Run()
}

func out(dir, name string, args ...string) (string, error) {
	c := exec.Command(name, args...)
	c.Dir, c.Stderr = dir, os.Stderr
	b, err := c.Output()
	return strings.TrimSpace(string(b)), err
}
