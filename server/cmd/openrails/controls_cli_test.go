package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/open-rails/openrails/server/internal/heldmail"
)

func TestMerchantRebillsCommandRefusesLoudly(t *testing.T) {
	t.Setenv("PUBLIC_URL", "")
	for _, args := range [][]string{
		{"merchant", "rebills", "hold", "--merchant", "alpha", "--by", "ops", "--reason", "incident"},
		{"merchant", "rebills", "release", "--all-merchants", "--by", "ops", "--reason", "resolved"},
		{"merchant", "rebills"},
		{"--config", "/nonexistent/config.yaml", "merchant", "rebills", "hold", "--all-merchants"},
	} {
		cmd := newRootCmd()
		cmd.SetArgs(args)
		cmd.SilenceUsage = true
		cmd.SilenceErrors = true
		err := cmd.Execute()
		if err == nil {
			t.Fatalf("args=%v: expected retired command error, got nil", args)
		}
		for _, want := range []string{
			"`openrails merchant rebills` was retired",
			"openrails merchant writes limited",
			"openrails merchant writes full",
		} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("args=%v: error %q missing %q", args, err.Error(), want)
			}
		}
	}
}

func TestPrintHeldMailOffer(t *testing.T) {
	oldest := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	newest := time.Date(2026, 12, 30, 12, 30, 0, 0, time.UTC)

	var empty bytes.Buffer
	printHeldMailOffer(&empty, "alpha", heldmail.Summary{Count: 0})
	if empty.Len() != 0 {
		t.Fatalf("expected no output for 0 held emails, got %q", empty.String())
	}

	var one bytes.Buffer
	printHeldMailOffer(&one, "alpha", heldmail.Summary{Count: 1, OldestAt: &oldest, NewestAt: &oldest})
	for _, want := range []string{
		"1 customer email remains held from read-only mode",
		"2026-12-29T10:00:00Z",
		"none were sent automatically",
		"openrails merchant held-mail list --merchant alpha",
		"openrails merchant held-mail release --merchant alpha",
		"openrails merchant held-mail discard --merchant alpha",
	} {
		if !strings.Contains(one.String(), want) {
			t.Fatalf("singular offer missing %q:\n%s", want, one.String())
		}
	}

	var many bytes.Buffer
	printHeldMailOffer(&many, "beta", heldmail.Summary{Count: 3, OldestAt: &oldest, NewestAt: &newest})
	for _, want := range []string{
		"3 customer emails remain held from read-only mode",
		"oldest 2026-12-29T10:00:00Z, newest 2026-12-30T12:30:00Z",
	} {
		if !strings.Contains(many.String(), want) {
			t.Fatalf("plural offer missing %q:\n%s", want, many.String())
		}
	}
}

func TestParseHeldMailFilters(t *testing.T) {
	if _, _, _, err := parseHeldMailFilters("not-a-uuid", "", ""); err == nil {
		t.Fatal("expected error for invalid customer uuid")
	}
	if _, _, _, err := parseHeldMailFilters("", "not-a-time", ""); err == nil {
		t.Fatal("expected error for invalid --since")
	}
	if _, _, _, err := parseHeldMailFilters("", "", "not-a-time"); err == nil {
		t.Fatal("expected error for invalid --before")
	}
	cust, since, before, err := parseHeldMailFilters("", "2026-12-29T00:00:00Z", "2026-12-30T00:00:00Z")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !cust.IsZero() || since.Year() != 2026 || before.Day() != 30 {
		t.Fatalf("unexpected parsed filters: cust=%v since=%v before=%v", cust, since, before)
	}
}

func TestHeldMailMutationRejectsEmptyIDsWithAll(t *testing.T) {
	for _, verb := range []string{"release", "discard"} {
		cmd := newMerchantHeldMailCmd()
		cmd.SetArgs([]string{verb, "--merchant", "alpha", "--ids", "", "--all", "--by", "ops", "--reason", "check"})
		cmd.SilenceUsage = true
		cmd.SilenceErrors = true
		err := cmd.Execute()
		if err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
			t.Fatalf("%s --ids '' --all: err = %v, want mutually exclusive error", verb, err)
		}
	}
}
