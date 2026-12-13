package syntax

import "testing"

func TestParseHoldAllowance(t *testing.T) {
	valid := []struct {
		key      string
		wantKind HoldAllowanceKind
		wantKey  string
	}{
		{"balance", HoldAllowanceBalance, "balance"},
		{"seats", HoldAllowanceStandard, "seats"},
		{"api-calls_1", HoldAllowanceStandard, "api-calls_1"},
		{"limit:daily_usd", HoldAllowanceLimit, "daily_usd"},
		{"limit:spend-cap", HoldAllowanceLimit, "spend-cap"},
	}
	for _, tc := range valid {
		kind, key, err := ParseHoldAllowance(tc.key)
		if err != nil {
			t.Fatalf("ParseHoldAllowance(%q) unexpected error: %v", tc.key, err)
		}
		if kind != tc.wantKind || key != tc.wantKey {
			t.Fatalf("ParseHoldAllowance(%q) = (%v, %q), want (%v, %q)", tc.key, kind, key, tc.wantKind, tc.wantKey)
		}
	}

	invalid := []string{
		"",
		"limit:",
		"limit:balance",
		"limit:BAD",
		"limit:foo:bar",
		"limit:1abc",
		"BAD",
		"other:foo",
		"balance:usd",
	}
	for _, key := range invalid {
		if _, _, err := ParseHoldAllowance(key); err == nil {
			t.Fatalf("ParseHoldAllowance(%q) succeeded, want error", key)
		}
	}
}
