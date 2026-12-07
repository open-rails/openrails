package ledger

import (
	"fmt"
	"net/http"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// The currency registry lives in internal/shared/moneyutil; this file is the
// billing policy on top of it.

// DefaultCurrency is the explicit USD currency code used by callers that want
// USD. It is a declared config default (the FX base/accounting unit), never a
// substitute for a currency a payment, price or transaction failed to carry.
const DefaultCurrency = "USD"

// normalizeCurrency upper-cases the code, so built-in currency codes are
// case-insensitive ("usd" == "USD"). Registry keys are upper.
func normalizeCurrency(c string) string {
	return moneyutil.NormalizeCurrency(c)
}

// NormalizeCurrency upper-cases built-in currency codes. It is exported for
// sibling modules that key native-money rows by currency but still rely on this
// package's registry as the source of truth.
func NormalizeCurrency(c string) string {
	return normalizeCurrency(c)
}

// IsMerchantUnit reports whether code is a merchant's own unit, not a
// registry currency: prepaid, never owed or converted.
func IsMerchantUnit(code string) bool { return currency.IsUnitCode(code) }

// chargeCurrency refuses (currency_unsupported, naming param) a code that is
// neither a registry currency nor one of the units r declares: what usage and
// running charges may be in. A unit draws its wallet; a currency is owed.
func chargeCurrency(r currency.Registry, param, code string) error {
	if _, ok := r.Lookup(code); ok {
		return nil
	}
	return apperr.New(http.StatusBadRequest, billing.CodeCurrencyUnsupported, fmt.Sprintf("unknown currency %q", code)).WithParam(param)
}

// RequireBillingCurrency validates a currency against the supported registry.
func RequireBillingCurrency(code string) error {
	return moneyutil.ValidateCurrency(code)
}

// CurrencyDecimals returns the scale of a supported currency.
func CurrencyDecimals(code string) (int, error) {
	decimals, ok := moneyutil.CurrencyScale(code)
	if !ok {
		return 0, fmt.Errorf("money: unknown currency %q", code)
	}
	return decimals, nil
}
