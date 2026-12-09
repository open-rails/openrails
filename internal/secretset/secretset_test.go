package secretset

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestMaskHint(t *testing.T) {
	cases := map[string]string{
		"":                         "…",
		"short":                    "…",
		"1234567":                  "…",
		"12345678":                 "…5678",
		"whsec_super_secret_9f3a":  "…9f3a",
		"ccbill_token_01234567890": "…7890",
	}
	for in, want := range cases {
		if got := MaskHint(in); got != want {
			t.Errorf("MaskHint(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestGenerateToken(t *testing.T) {
	if _, err := GenerateToken(0); err == nil {
		t.Fatal("expected error for 0 bytes")
	}
	if _, err := GenerateToken(-1); err == nil {
		t.Fatal("expected error for negative bytes")
	}
	pattern := regexp.MustCompile(`^[A-Za-z0-9_-]{40}$`)
	seen := map[string]bool{}
	for range 32 {
		tok, err := GenerateToken(30)
		if err != nil {
			t.Fatalf("GenerateToken(30): %v", err)
		}
		if !pattern.MatchString(tok) {
			t.Fatalf("token %q did not match 40-char URL-safe base64url", tok)
		}
		if seen[tok] {
			t.Fatalf("duplicate token generated: %q", tok)
		}
		seen[tok] = true
	}
}

func TestRingMultiRotationExpiryAndRevoke(t *testing.T) {
	base := time.Date(2026, 12, 8, 12, 0, 0, 123456789, time.UTC)
	grace := 24 * time.Hour

	var r Ring
	if _, err := r.Rotate("   ", base, grace); err == nil {
		t.Fatal("expected error on empty secret")
	}

	// First install: sets Current, no Retiring.
	e1, err := r.Rotate("secret_alpha_1111", base, grace)
	if err != nil {
		t.Fatalf("Rotate 1: %v", err)
	}
	if e1.Hint != "…1111" || e1.ID == "" || len(r.Retiring) != 0 {
		t.Fatalf("unexpected initial state: e1=%+v retiring=%d", e1, len(r.Retiring))
	}

	// Second rotation +1h: e1 demoted to Retiring (expires at base+25h).
	t2 := base.Add(1 * time.Hour)
	e2, err := r.Rotate("secret_beta_2222", t2, grace)
	if err != nil {
		t.Fatalf("Rotate 2: %v", err)
	}

	// Third rotation +3h: e2 demoted (expires at base+27h), e1 ALSO stays valid!
	t3 := base.Add(3 * time.Hour)
	e3, err := r.Rotate("secret_gamma_3333", t3, grace)
	if err != nil {
		t.Fatalf("Rotate 3: %v", err)
	}

	if len(r.Retiring) != 2 {
		t.Fatalf("retiring count = %d, want 2", len(r.Retiring))
	}
	// Newest retiring first: e2, then e1.
	if r.Retiring[0].ID != e2.ID || r.Retiring[1].ID != e1.ID {
		t.Fatalf("retiring order = [%s, %s], want [%s, %s]", r.Retiring[0].ID, r.Retiring[1].ID, e2.ID, e1.ID)
	}

	// All three verify at t3.
	for _, want := range []struct {
		val string
		id  string
	}{
		{"secret_gamma_3333", e3.ID},
		{"secret_beta_2222", e2.ID},
		{"secret_alpha_1111", e1.ID},
	} {
		gotID, ok := r.Verify(want.val, t3)
		if !ok || gotID != want.id {
			t.Fatalf("Verify(%q) = (%q, %v), want (%q, true)", want.val, gotID, ok, want.id)
		}
	}
	if _, ok := r.Verify("secret_wrong_0000", t3); ok {
		t.Fatal("wrong secret must not verify")
	}

	// ActiveValues returns Current then unexpired Retiring.
	active := r.ActiveValues(t3)
	wantActive := []string{"secret_gamma_3333", "secret_beta_2222", "secret_alpha_1111"}
	if strings.Join(active, ",") != strings.Join(wantActive, ",") {
		t.Fatalf("ActiveValues = %v, want %v", active, wantActive)
	}

	// Revoke must NEVER remove Current.
	if r.Revoke(e3.ID, t3) {
		t.Fatal("Revoke must not remove Current")
	}
	if r.Current == nil || r.Current.ID != e3.ID {
		t.Fatal("Current was unexpectedly altered by Revoke")
	}

	// Revoke unknown ID returns false.
	if r.Revoke("sec_nonexistent", t3) {
		t.Fatal("Revoke of unknown ID must return false")
	}

	// Revoke e2 removes ONLY e2, keeping Current (e3) and e1 valid.
	if !r.Revoke(e2.ID, t3) {
		t.Fatal("expected Revoke(e2) to succeed")
	}
	if _, ok := r.Verify("secret_beta_2222", t3); ok {
		t.Fatal("revoked e2 must no longer verify")
	}
	if id, ok := r.Verify("secret_alpha_1111", t3); !ok || id != e1.ID {
		t.Fatalf("e1 should remain valid after revoking e2: id=%q ok=%v", id, ok)
	}
	if id, ok := r.Verify("secret_gamma_3333", t3); !ok || id != e3.ID {
		t.Fatalf("Current e3 should remain valid after revoking e2: id=%q ok=%v", id, ok)
	}

	// Exact expiry of e1 (t2 + 24h = base + 25h): strictly expired.
	e1Expiry := t2.UTC().Truncate(time.Microsecond).Add(grace)
	if _, ok := r.Verify("secret_alpha_1111", e1Expiry.Add(-time.Microsecond)); !ok {
		t.Fatal("e1 should verify 1us before expiry")
	}
	if _, ok := r.Verify("secret_alpha_1111", e1Expiry); ok {
		t.Fatal("e1 must not verify at exact expiry")
	}
	summary := r.Summary(e1Expiry)
	if summary.Current == nil || summary.Current.ID != e3.ID || summary.Current.Hint != "…3333" || len(summary.Retiring) != 0 {
		t.Fatalf("unexpected Summary at expiry: %+v", summary)
	}

	// Prune removes expired entries from slice.
	r.Prune(e1Expiry)
	if len(r.Retiring) != 0 {
		t.Fatalf("Retiring after Prune = %d, want 0", len(r.Retiring))
	}
}

func TestRingRotateIdempotentOnSameValue(t *testing.T) {
	base := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	grace := 24 * time.Hour

	var r Ring
	e1, err := r.Rotate("secret_first_1111", base, grace)
	if err != nil {
		t.Fatalf("Rotate 1: %v", err)
	}
	e2, err := r.Rotate("secret_second_2222", base.Add(time.Hour), grace)
	if err != nil {
		t.Fatalf("Rotate 2: %v", err)
	}
	wantExpiry := r.Retiring[0].ExpiresAt.UTC()

	// Rotating with the same Current value (even with whitespace) must be a no-op:
	// keep Current ID/CreatedAt, keep Retiring intact, and never demote Current.
	got, err := r.Rotate("  secret_second_2222  ", base.Add(2*time.Hour), grace)
	if err != nil {
		t.Fatalf("idempotent Rotate: %v", err)
	}
	if got.ID != e2.ID || !got.CreatedAt.Equal(e2.CreatedAt) {
		t.Fatalf("idempotent Rotate returned %+v, want %+v", got, e2)
	}
	if len(r.Retiring) != 1 || r.Retiring[0].ID != e1.ID || !r.Retiring[0].ExpiresAt.Equal(wantExpiry) {
		t.Fatalf("idempotent Rotate altered Retiring: %+v", r.Retiring)
	}

	// Once e1 expires, an idempotent Rotate still prunes e1 without demoting Current.
	got, err = r.Rotate("secret_second_2222", base.Add(25*time.Hour), grace)
	if err != nil {
		t.Fatalf("post-expiry idempotent Rotate: %v", err)
	}
	if got.ID != e2.ID || len(r.Retiring) != 0 {
		t.Fatalf("post-expiry idempotent Rotate: got=%+v retiring=%d", got, len(r.Retiring))
	}
}

func TestRingCapEnforcement(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	var r Ring
	for i := range MaxRetiring + 5 {
		if _, err := r.Rotate(fmt.Sprintf("secret_rotation_%04d", i), now.Add(time.Duration(i)*time.Minute), 24*time.Hour); err != nil {
			t.Fatalf("Rotate %d: %v", i, err)
		}
	}
	if len(r.Retiring) != MaxRetiring {
		t.Fatalf("len(Retiring) = %d, want %d", len(r.Retiring), MaxRetiring)
	}
	checkAt := now.Add(20 * time.Minute)
	// Current is the last secret (MaxRetiring+4); newest retiring is MaxRetiring+3; oldest kept retiring is 4.
	if _, ok := r.Verify(fmt.Sprintf("secret_rotation_%04d", MaxRetiring+4), checkAt); !ok {
		t.Fatal("current must verify")
	}
	if _, ok := r.Verify(fmt.Sprintf("secret_rotation_%04d", 4), checkAt); !ok {
		t.Fatal("oldest within cap must verify")
	}
	if _, ok := r.Verify("secret_rotation_0003", checkAt); ok {
		t.Fatal("entry evicted by cap must not verify")
	}
}

func TestVerifyFuncChecksAllActiveEntriesWithoutEarlyExit(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	var r Ring
	e1, _ := r.Rotate("first_secret_1111", now, 24*time.Hour)
	e2, _ := r.Rotate("second_secret_2222", now.Add(time.Minute), 24*time.Hour)
	e3, _ := r.Rotate("third_secret_3333", now.Add(2*time.Minute), 24*time.Hour)

	var visited []string
	id, ok := r.VerifyFunc(now.Add(3*time.Minute), func(secret string) bool {
		visited = append(visited, secret)
		return secret == "third_secret_3333"
	})
	if !ok || id != e3.ID {
		t.Fatalf("VerifyFunc current: id=%q ok=%v, want %q", id, ok, e3.ID)
	}
	if len(visited) != 3 {
		t.Fatalf("VerifyFunc must visit all 3 active entries without early exit, visited %d: %v", len(visited), visited)
	}

	visited = nil
	id, ok = r.VerifyFunc(now.Add(3*time.Minute), func(secret string) bool {
		visited = append(visited, secret)
		return secret == "first_secret_1111"
	})
	if !ok || id != e1.ID {
		t.Fatalf("VerifyFunc retiring: id=%q ok=%v, want %q", id, ok, e1.ID)
	}
	if len(visited) != 3 {
		t.Fatalf("VerifyFunc retiring visited %d, want 3", len(visited))
	}

	// Revoke e2 -> only 2 active entries visited.
	r.Revoke(e2.ID, now.Add(4*time.Minute))
	visited = nil
	if _, ok := r.VerifyFunc(now.Add(4*time.Minute), func(secret string) bool {
		visited = append(visited, secret)
		return false
	}); ok {
		t.Fatal("expected false when fn matches nothing")
	}
	if len(visited) != 2 {
		t.Fatalf("after revoking e2, visited %d entries, want 2", len(visited))
	}
}

func TestLogAndFormatRedactionAndSummary(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	const s1 = "super_secret_raw_value_alpha_1111"
	const s2 = "super_secret_raw_value_beta_2222"

	var r Ring
	_, _ = r.Rotate(s1, now, 24*time.Hour)
	_, _ = r.Rotate(s2, now.Add(time.Minute), 24*time.Hour)

	formatted := fmt.Sprintf("%s %v %#v %s %#v", r, r, r, *r.Current, *r.Current)
	for _, raw := range []string{s1, s2} {
		if strings.Contains(formatted, raw) {
			t.Fatalf("formatted output leaked secret %q: %s", raw, formatted)
		}
	}

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
	logger.Info("ring check", "ring", r, "current", *r.Current, "retiring", r.Retiring[0])
	for _, raw := range []string{s1, s2} {
		if strings.Contains(logBuf.String(), raw) {
			t.Fatalf("slog output leaked secret %q: %s", raw, logBuf.String())
		}
	}

	summaryBytes, err := json.Marshal(r.Summary(now.Add(2 * time.Minute)))
	if err != nil {
		t.Fatalf("marshal summary: %v", err)
	}
	for _, raw := range []string{s1, s2} {
		if strings.Contains(string(summaryBytes), raw) {
			t.Fatalf("Summary JSON leaked secret %q: %s", raw, string(summaryBytes))
		}
	}
	if !strings.Contains(string(summaryBytes), "…2222") || !strings.Contains(string(summaryBytes), "…1111") {
		t.Fatalf("Summary JSON missing expected hints: %s", string(summaryBytes))
	}
}

func TestSummaryVsSummaryWithValues(t *testing.T) {
	base := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	grace := 24 * time.Hour
	const (
		s1 = "ccbill_token_alpha_0123456789abcdef_1111"
		s2 = "ccbill_token_beta_0123456789abcdef_2222"
		s3 = "ccbill_token_gamma_0123456789abcdef_3333"
	)

	var r Ring
	if _, err := r.Rotate(s1, base, grace); err != nil {
		t.Fatalf("Rotate 1: %v", err)
	}
	if _, err := r.Rotate(s2, base.Add(1*time.Hour), grace); err != nil {
		t.Fatalf("Rotate 2: %v", err)
	}
	if _, err := r.Rotate(s3, base.Add(3*time.Hour), grace); err != nil {
		t.Fatalf("Rotate 3: %v", err)
	}

	// While both s1 (expires base+25h) and s2 (expires base+27h) are unexpired:
	checkAt := base.Add(4 * time.Hour)
	secretFree := r.Summary(checkAt)
	if secretFree.Current == nil || secretFree.Current.Value != "" {
		t.Fatalf("Summary must omit Current.Value, got %+v", secretFree.Current)
	}
	if len(secretFree.Retiring) != 2 || secretFree.Retiring[0].Value != "" || secretFree.Retiring[1].Value != "" {
		t.Fatalf("Summary must omit Retiring values, got %+v", secretFree.Retiring)
	}
	secretFreeJSON, err := json.Marshal(secretFree)
	if err != nil {
		t.Fatalf("marshal secret-free summary: %v", err)
	}
	for _, raw := range []string{s1, s2, s3} {
		if strings.Contains(string(secretFreeJSON), raw) {
			t.Fatalf("Summary JSON leaked %q: %s", raw, string(secretFreeJSON))
		}
	}

	withVals := r.SummaryWithValues(checkAt)
	if withVals.Current == nil || withVals.Current.Value != s3 || withVals.Current.Hint != "…3333" {
		t.Fatalf("SummaryWithValues Current = %+v, want value %q", withVals.Current, s3)
	}
	if len(withVals.Retiring) != 2 || withVals.Retiring[0].Value != s2 || withVals.Retiring[1].Value != s1 {
		t.Fatalf("SummaryWithValues Retiring = %+v, want [%q, %q]", withVals.Retiring, s2, s1)
	}

	// Once s1 expires at base+25h, SummaryWithValues excludes s1 while retaining s2 and s3.
	afterS1Expiry := base.Add(25 * time.Hour)
	partial := r.SummaryWithValues(afterS1Expiry)
	if partial.Current == nil || partial.Current.Value != s3 {
		t.Fatalf("SummaryWithValues after s1 expiry Current = %+v", partial.Current)
	}
	if len(partial.Retiring) != 1 || partial.Retiring[0].Value != s2 {
		t.Fatalf("SummaryWithValues after s1 expiry Retiring = %+v, want only %q", partial.Retiring, s2)
	}

	// Nil ring returns empty summary.
	var nilRing *Ring
	if empty := nilRing.SummaryWithValues(checkAt); empty.Current != nil || len(empty.Retiring) != 0 {
		t.Fatalf("nil SummaryWithValues = %+v, want empty", empty)
	}
}
