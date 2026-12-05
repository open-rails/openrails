package ledger

import (
	"errors"
	"testing"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// A running charge or usage is in a registry currency (owed) or one of the
// merchant's declared units (drawn from its wallet); an undeclared unit or an
// unknown code is currency_unsupported.
func TestChargeCurrencyTakesDeclaredUnits(t *testing.T) {
	credits, err := currency.Unit("CREDITS", "Credits", "", 2)
	if err != nil {
		t.Fatal(err)
	}
	declared, err := currency.NewRegistry([]currency.Units{credits})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name     string
		registry currency.Registry
		code     string
		ok       bool
	}{
		{"registry-currency", declared, "USD", true},
		{"declared-unit", declared, "CREDITS", true},
		{"undeclared-unit", declared, "GEMS", false},
		{"unit-of-no-merchant", currency.Registry{}, "CREDITS", false},
		{"unknown-iso-code", declared, "XYZ", false},
	} {
		err := chargeCurrency(c.registry, "currency", c.code)
		if c.ok {
			if err != nil {
				t.Errorf("%s: %v", c.name, err)
			}
			continue
		}
		var refusal *apperr.Error
		if !errors.As(err, &refusal) || refusal.Code != billing.CodeCurrencyUnsupported || refusal.Param != "currency" {
			t.Errorf("%s: %v, want currency_unsupported naming currency", c.name, err)
		}
	}
}
