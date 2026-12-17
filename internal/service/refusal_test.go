package service

import (
	"net/http"
	"strings"
	"testing"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/modules/checkout"
	"github.com/open-rails/openrails/internal/modules/invoices"
	"github.com/open-rails/openrails/internal/modules/subscriptions"
)

func TestRefusalOfInsufficientCreditsUsesRegisteredType(t *testing.T) {
	got := RefusalOf(invoices.ErrBalanceShort)
	if got == nil {
		t.Fatalf("RefusalOf(invoices.ErrBalanceShort) = nil")
	}
	if got.HTTPStatus != http.StatusPaymentRequired {
		t.Fatalf("status = %d, want %d", got.HTTPStatus, http.StatusPaymentRequired)
	}
	if got.Code != billing.CodeInsufficientCredits {
		t.Fatalf("code = %q, want %q", got.Code, billing.CodeInsufficientCredits)
	}
	if got.Type != billing.ErrorTypeInvalidRequest {
		t.Fatalf("type = %q, want %q", got.Type, billing.ErrorTypeInvalidRequest)
	}
	if v := got.Violation(); v != "" {
		t.Fatalf("unexpected registry violation: %s", v)
	}
}

func TestRequireIdempotencyKeyQuery(t *testing.T) {
	got, err := RequireIdempotencyKeyQuery("  pay-key-1  ")
	if err != nil {
		t.Fatalf("valid key refused: %v", err)
	}
	if got != "pay-key-1" {
		t.Fatalf("trimmed key = %q, want %q", got, "pay-key-1")
	}

	cases := []struct {
		name    string
		input   string
		code    billing.ErrorCode
		message string
	}{
		{
			name:    "empty",
			input:   "   ",
			code:    billing.CodeIdempotencyKeyRequired,
			message: "The operation needs an idempotency_key query parameter.",
		},
		{
			name:  "too long",
			input: strings.Repeat("a", 256),
			code:  billing.CodeInvalidParam,
		},
		{
			name:  "contains PAN",
			input: "4242424242424242",
			code:  billing.CodeInvalidParam,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := RequireIdempotencyKeyQuery(tc.input)
			refusal := RefusalOf(err)
			if refusal == nil {
				t.Fatalf("expected refusal, got %v", err)
			}
			if refusal.HTTPStatus != http.StatusBadRequest {
				t.Fatalf("status = %d, want %d", refusal.HTTPStatus, http.StatusBadRequest)
			}
			if refusal.Code != tc.code {
				t.Fatalf("code = %q, want %q", refusal.Code, tc.code)
			}
			if refusal.Param == nil || *refusal.Param != "idempotency_key" {
				t.Fatalf("param = %v, want %q", refusal.Param, "idempotency_key")
			}
			if tc.message != "" && refusal.Message != tc.message {
				t.Fatalf("message = %q, want %q", refusal.Message, tc.message)
			}
		})
	}
}

func TestRefusalOfPriceCurrencyMismatchConsistent422(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{name: "subscription sentinel", err: subscriptions.ErrPriceCurrencyMismatch},
		{name: "tier change cross currency", err: checkout.ErrTierChangeCrossCurrency},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := RefusalOf(tc.err)
			if got == nil {
				t.Fatalf("RefusalOf(%v) = nil", tc.err)
			}
			if got.HTTPStatus != http.StatusUnprocessableEntity {
				t.Fatalf("status = %d, want %d", got.HTTPStatus, http.StatusUnprocessableEntity)
			}
			if got.Code != billing.CodePriceChangeCurrencyMismatch {
				t.Fatalf("code = %q, want %q", got.Code, billing.CodePriceChangeCurrencyMismatch)
			}
			if got.Param == nil || *got.Param != "price_id" {
				t.Fatalf("param = %v, want price_id", got.Param)
			}
			if v := got.Violation(); v != "" {
				t.Fatalf("unexpected registry violation: %s", v)
			}
		})
	}
}
