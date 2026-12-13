package main

import (
	"errors"
	"slices"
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
