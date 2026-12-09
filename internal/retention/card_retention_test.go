package retention

import (
	"testing"
	"time"
)

func TestCardRetentionConstants(t *testing.T) {
	if ClosedCardRetention != 30*Day {
		t.Fatalf("ClosedCardRetention = %v, want 30d", ClosedCardRetention)
	}
	if CompromisedCardRetention != 45*Day {
		t.Fatalf("CompromisedCardRetention = %v, want 45d", CompromisedCardRetention)
	}
	if ExpiredCardRetentionMonths != 13 {
		t.Fatalf("ExpiredCardRetentionMonths = %d, want 13", ExpiredCardRetentionMonths)
	}
	if SupersededCredentialRetention != 7*Day {
		t.Fatalf("SupersededCredentialRetention = %v, want 7d", SupersededCredentialRetention)
	}
	if CardRetentionDailyCap != 1000 {
		t.Fatalf("CardRetentionDailyCap = %d, want 1000", CardRetentionDailyCap)
	}
}

func TestCardExpiryAtAndExpiredCardDueAt(t *testing.T) {
	exp, ok := CardExpiryAt(2025, 1)
	if !ok {
		t.Fatal("expected valid expiry for 2025-01")
	}
	wantExp := time.Date(2025, time.February, 1, 0, 0, 0, 0, time.UTC)
	if !exp.Equal(wantExp) {
		t.Fatalf("CardExpiryAt(2025, 1) = %v, want %v", exp, wantExp)
	}
	due := ExpiredCardDueAt(exp)
	wantDue := time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC)
	if !due.Equal(wantDue) {
		t.Fatalf("ExpiredCardDueAt = %v, want %v", due, wantDue)
	}

	expDec, ok := CardExpiryAt(2025, 12)
	if !ok {
		t.Fatal("expected valid expiry for 2025-12")
	}
	wantDec := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	if !expDec.Equal(wantDec) {
		t.Fatalf("CardExpiryAt(2025, 12) = %v, want %v", expDec, wantDec)
	}

	for _, tc := range [][2]int{{0, 0}, {2025, 0}, {2025, 13}, {1999, 6}, {2200, 1}} {
		if _, ok := CardExpiryAt(tc[0], tc[1]); ok {
			t.Fatalf("CardExpiryAt(%d, %d) unexpectedly valid", tc[0], tc[1])
		}
	}
}
