package models

import (
	"strings"
	"testing"

	"github.com/open-rails/openrails/catalog"
)

// A top-up of CREDITS listed in EUR, paid in USD, is refused saying so,
// not as a price or scale it does not have.
func TestTopUpInAnotherCurrencyNamesBoth(t *testing.T) {
	policy := &catalog.CreditGrantSpec{Currency: "CREDITS", FromPayment: true, UnitPrice: &catalog.UnitPrice{Amount: 1_000_000, Currency: "EUR"}}
	_, err := AcceptCreditGrant(policy, "USD", 10_000_000, 2)
	if err == nil || !strings.Contains(err.Error(), "quoted in EUR and paid in USD") {
		t.Fatalf("got %v, want a refusal naming EUR and USD", err)
	}
	policy.UnitPrice.Currency = "USD"
	policy.UnitPrice.Amount = 0
	if _, err := AcceptCreditGrant(policy, "USD", 10_000_000, 2); err == nil || !strings.Contains(err.Error(), "no positive unit price") {
		t.Fatalf("got %v, want a refusal of the unit price", err)
	}
}
