package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestCreateSignedTagsCleansUpOnPartialFailure(t *testing.T) {
	t.Run("deletes already-created local tags when signing a later tag fails", func(t *testing.T) {
		var calls [][]string
		signErr := errors.New("gpg failed to sign the data")
		run := func(_ string, name string, args ...string) error {
			calls = append(calls, append([]string{name}, args...))
			if name == "git" && len(args) >= 4 && args[0] == "tag" && args[1] == "-s" && args[3] == "server/v0.296.0" {
				return signErr
			}
			return nil
		}

		refs, err := createSignedTags(run, "v0.296.0", "v0.296.0", "deadbeef", []string{"v0.296.0", "server/v0.296.0"})
		if !errors.Is(err, signErr) {
			t.Fatalf("err = %v, want %v", err, signErr)
		}
		if refs != nil {
			t.Fatalf("refs = %v, want nil", refs)
		}

		wantDelete := []string{"git", "tag", "-d", "v0.296.0"}
		if len(calls) != 3 || !slices.Equal(calls[2], wantDelete) {
			t.Fatalf("calls = %v, want cleanup %v as third call", calls, wantDelete)
		}
	})

	t.Run("does not run git tag -d when the first tag fails", func(t *testing.T) {
		var calls [][]string
		signErr := errors.New("gpg failed")
		run := func(_ string, name string, args ...string) error {
			calls = append(calls, append([]string{name}, args...))
			return signErr
		}

		_, err := createSignedTags(run, "v0.296.0", "v0.296.0", "deadbeef", []string{"v0.296.0", "server/v0.296.0"})
		if !errors.Is(err, signErr) {
			t.Fatalf("err = %v, want %v", err, signErr)
		}
		if len(calls) != 1 {
			t.Fatalf("calls = %v, want only 1 tag attempt with no tag -d", calls)
		}
	})

	t.Run("returns all tag refs on success", func(t *testing.T) {
		var calls [][]string
		run := func(_ string, name string, args ...string) error {
			calls = append(calls, append([]string{name}, args...))
			return nil
		}

		refs, err := createSignedTags(run, "v0.296.0", "v0.296.0: note", "deadbeef", []string{"v0.296.0", "server/v0.296.0"})
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		wantRefs := []string{"refs/tags/v0.296.0", "refs/tags/server/v0.296.0"}
		if !slices.Equal(refs, wantRefs) {
			t.Fatalf("refs = %v, want %v", refs, wantRefs)
		}
		if len(calls) != 2 {
			t.Fatalf("calls = %v, want 2 tag calls", calls)
		}
	})
}

func TestReleaseUsesTheReleasersIdentity(t *testing.T) {
	for _, name := range []string{"git", "ssh-keygen"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skipf("%s is unavailable: %v", name, err)
		}
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	global := filepath.Join(home, "gitconfig")
	if err := os.WriteFile(global, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	for _, name := range []string{"GIT_AUTHOR_NAME", "GIT_AUTHOR_EMAIL", "GIT_COMMITTER_NAME", "GIT_COMMITTER_EMAIL"} {
		t.Setenv(name, "")
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}
	git := func(t *testing.T, dir string, args ...string) string {
		t.Helper()
		value, err := out(dir, "git", args...)
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return value
	}

	t.Run("refuses without an identity", func(t *testing.T) {
		dir := t.TempDir()
		git(t, dir, "init", "-q", "-b", "master")
		if owner, err := releaser(dir); err == nil {
			t.Fatalf("releaser returned %q without a configured identity", owner)
		}
	})

	t.Run("prepares and tags as the configured releaser without touching shared config", func(t *testing.T) {
		const identity = "Release Tester <release@example.test>"
		dir := t.TempDir()
		repo, bare := filepath.Join(dir, "repo"), filepath.Join(dir, "origin.git")
		key := filepath.Join(dir, "key")
		if err := cmd(dir, "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", key); err != nil {
			t.Fatalf("generate signing key: %v", err)
		}
		git(t, dir, "init", "-q", "-b", "master", repo)
		git(t, repo, "config", "user.name", "Release Tester")
		git(t, repo, "config", "user.email", "release@example.test")
		git(t, repo, "config", "gpg.format", "ssh")
		git(t, repo, "config", "user.signingkey", key)
		git(t, repo, "commit", "-q", "--allow-empty", "-m", "Initial commit")
		git(t, dir, "init", "-q", "--bare", bare)
		git(t, repo, "remote", "add", "origin", bare)
		git(t, repo, "push", "-q", "origin", "master")
		git(t, repo, "fetch", "-q", "origin")

		git(t, repo, "switch", "-q", "-c", "rc/test-release")
		git(t, repo, "config", "--local", "--unset", "user.signingkey")
		git(t, repo, "config", "user.name", "Fallback")
		git(t, repo, "config", "user.email", "fallback@example.test")
		rcConfig := filepath.Join(dir, "release.gitconfig")
		for keyName, value := range map[string]string{
			"user.name": "Release Tester", "user.email": "release@example.test", "user.signingkey": key,
		} {
			git(t, repo, "config", "--file", rcConfig, keyName, value)
		}
		git(t, repo, "config", "includeIf.onbranch:rc/**.path", rcConfig)

		readFile := func(path string) []byte {
			t.Helper()
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			return data
		}
		config := filepath.Join(repo, ".git", "config")
		before := readFile(config)
		signer, err := releaseSigner(repo)
		if err != nil || signer.owner != identity {
			t.Fatalf("releaser = %q, %v, want %q", signer.owner, err, identity)
		}
		t.Chdir(repo)
		work := filepath.Join(dir, "worktree")
		if err := allocate(work, "chore/release-v9.9.9", "master", signer.owner); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(work, "release.txt"), []byte("release\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		git(t, work, "add", "release.txt")
		if err := signer.commit(work, "Release v9.9.9"); err != nil {
			t.Fatalf("sign release commit: %v", err)
		}
		head := git(t, work, "rev-parse", "HEAD")
		tags := []string{"v9.9.9", "server/v9.9.9"}
		if _, err := createSignedTags(cmd, "v9.9.9", "v9.9.9", head, tags); err != nil {
			t.Fatal(err)
		}

		if after := readFile(config); !bytes.Equal(before, after) {
			t.Fatalf("shared git config changed\nbefore:\n%s\nafter:\n%s", before, after)
		}
		admin := git(t, work, "rev-parse", "--absolute-git-dir")
		var receipt struct {
			Owner string `json:"owner"`
		}
		if err := json.Unmarshal(readFile(filepath.Join(admin, "OWNER.json")), &receipt); err != nil {
			t.Fatal(err)
		}
		if receipt.Owner != identity {
			t.Fatalf("receipt owner = %q, want %q", receipt.Owner, identity)
		}
		if got, want := git(t, work, "log", "-1", "--format=%an <%ae>|%cn <%ce>"), identity+"|"+identity; got != want {
			t.Fatalf("commit identities = %q, want %q", got, want)
		}
		if !strings.Contains(git(t, work, "cat-file", "-p", head), "gpgsig") {
			t.Fatal("release commit is unsigned")
		}
		for _, tag := range tags {
			ref := "refs/tags/" + tag
			if got := git(t, repo, "for-each-ref", "--format=%(taggername) %(taggeremail)", ref); got != identity {
				t.Fatalf("%s tagger = %q, want %q", tag, got, identity)
			}
			if !strings.Contains(git(t, repo, "cat-file", "-p", ref), "-----BEGIN SSH SIGNATURE-----") {
				t.Fatalf("%s is missing its SSH signature", tag)
			}
		}
	})
}
