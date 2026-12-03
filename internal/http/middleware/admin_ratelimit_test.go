package middleware

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/abusestate"
	"github.com/open-rails/openrails/internal/billingauth"
)

func TestAdminActorKeyAndLockoutIsolation(t *testing.T) {
	ctx := context.Background()
	limiter := NewAdminOperationLimiter(slog.Default(), abusestate.New(slog.Default(), nil))

	sharedUUID := uuid.New()
	attacker := billingauth.Staff{
		Identity: billingauth.Identity{
			Issuer:      "https://evil.merchant.example",
			Subject:     sharedUUID.String(),
			SubjectKind: billingauth.SubjectUser,
			Invoker:     billingauth.Invoker{Issuer: "https://evil.merchant.example", ID: strings.ToUpper(sharedUUID.String())},
		},
	}
	victim := billingauth.Staff{
		Identity: billingauth.Identity{
			Issuer:      "https://auth.openrails.example",
			Subject:     sharedUUID.String(),
			SubjectKind: billingauth.SubjectUser,
			Invoker:     billingauth.Invoker{Issuer: "https://auth.openrails.example", ID: sharedUUID.String()},
		},
	}

	// Attacker exhausts the extend limit (3/min) and trips lockout.
	for i := range 3 {
		if err := limiter.AdmitStaff(ctx, attacker, AdminOperationExtend, 1, "req"); err != nil {
			t.Fatalf("attacker call %d unexpectedly failed: %v", i+1, err)
		}
	}
	var rlErr *AdminRateLimitError
	if err := limiter.AdmitStaff(ctx, attacker, AdminOperationExtend, 1, "req"); !errors.As(err, &rlErr) {
		t.Fatalf("attacker 4th call: got %v, want *AdminRateLimitError", err)
	}

	// Victim sharing the same UUID under a different issuer is NOT locked out.
	if err := limiter.AdmitStaff(ctx, victim, AdminOperationExtend, 1, "req"); err != nil {
		t.Fatalf("victim under different issuer was locked out by cross-issuer collision: %v", err)
	}

	// Unlock accepts issuer-qualified UUID (case-insensitively on UUID) and clears attacker lockout.
	if err := limiter.Unlock(ctx, "https://evil.merchant.example|"+strings.ToUpper(sharedUUID.String()), "operator"); err != nil {
		t.Fatalf("Unlock UUID actor: %v", err)
	}
	if err := limiter.AdmitStaff(ctx, attacker, AdminOperationExtend, 1, "req"); err != nil {
		t.Fatalf("attacker after unlock: %v", err)
	}
}

func TestAdminOperationLimiterUnlockNonUUIDActor(t *testing.T) {
	ctx := context.Background()
	limiter := NewAdminOperationLimiter(slog.Default(), abusestate.New(slog.Default(), nil))

	external := billingauth.Staff{
		Identity: billingauth.Identity{
			Issuer:      "https://idp.partner.example",
			Subject:     "auth0|alice-admin",
			SubjectKind: billingauth.SubjectUser,
			Invoker:     billingauth.Invoker{Issuer: "https://idp.partner.example", ID: "auth0|alice-admin"},
		},
	}
	for range 3 {
		if err := limiter.AdmitStaff(ctx, external, AdminOperationExtend, 1, "req"); err != nil {
			t.Fatalf("external call failed: %v", err)
		}
	}
	var rlErr *AdminRateLimitError
	if err := limiter.AdmitStaff(ctx, external, AdminOperationExtend, 1, "req"); !errors.As(err, &rlErr) {
		t.Fatalf("expected lockout, got %v", err)
	}

	if err := limiter.Unlock(ctx, "https://idp.partner.example|auth0|alice-admin", "operator"); err != nil {
		t.Fatalf("Unlock non-UUID actor: %v", err)
	}
	if err := limiter.AdmitStaff(ctx, external, AdminOperationExtend, 1, "req"); err != nil {
		t.Fatalf("external actor after unlock: %v", err)
	}
}

func TestParseAdminActorValidation(t *testing.T) {
	id := uuid.New()
	got, err := ParseAdminActor("  https://auth.example | " + strings.ToUpper(id.String()) + "  ")
	if err != nil {
		t.Fatalf("ParseAdminActor UUID: %v", err)
	}
	if want := "https://auth.example|" + id.String(); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	got, err = ParseAdminActor("https://idp.example|auth0|123")
	if err != nil || got != "https://idp.example|auth0|123" {
		t.Fatalf("ParseAdminActor opaque with pipe: got %q, %v", got, err)
	}

	for _, bad := range []string{"", "   ", id.String(), "|subject", "issuer|", "|", "issuer|   "} {
		if _, err := ParseAdminActor(bad); err == nil {
			t.Errorf("ParseAdminActor(%q): want error, got nil", bad)
		}
	}
}
