package tax

import (
	"slices"
	"strings"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
)

// ResolveManualRates selects the most-specific active tax rate per tax_type
// matching addr from candidates (which are already filtered by merchant_id,
// country, and active = true).
//
// Specificity order: longest postal_code_prefix > matching state > country-wide.
// Returns matched rates sorted deterministically by (tax_type, id).
func ResolveManualRates(candidates []gen.BillingTaxRate, addr billing.TaxAddress) []gen.BillingTaxRate {
	country := strings.ToUpper(strings.TrimSpace(addr.Country))
	state := strings.ToUpper(strings.TrimSpace(addr.State))
	postal := strings.ToUpper(strings.TrimSpace(addr.PostalCode))

	bestByType := make(map[string]gen.BillingTaxRate)
	for _, r := range candidates {
		if !r.Active || r.Country != country {
			continue
		}
		if r.State != nil {
			if state == "" || !strings.EqualFold(*r.State, state) {
				continue
			}
		}
		if r.PostalCodePrefix != nil {
			prefix := strings.ToUpper(strings.TrimSpace(*r.PostalCodePrefix))
			if postal == "" || !strings.HasPrefix(postal, prefix) {
				continue
			}
		}
		prev, exists := bestByType[r.TaxType]
		if !exists || moreSpecific(r, prev) {
			bestByType[r.TaxType] = r
		}
	}

	out := make([]gen.BillingTaxRate, 0, len(bestByType))
	for _, r := range bestByType {
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b gen.BillingTaxRate) int {
		if c := strings.Compare(a.TaxType, b.TaxType); c != 0 {
			return c
		}
		return strings.Compare(a.ID.String(), b.ID.String())
	})
	return out
}

// moreSpecific reports whether a has strictly higher jurisdiction specificity
// than b: longest postal_code_prefix > matching state > country-wide.
func moreSpecific(a, b gen.BillingTaxRate) bool {
	aPostal, bPostal := prefixLen(a.PostalCodePrefix), prefixLen(b.PostalCodePrefix)
	if aPostal != bPostal {
		return aPostal > bPostal
	}
	aState, bState := a.State != nil, b.State != nil
	if aState != bState {
		return aState
	}
	return a.ID.String() < b.ID.String()
}

func prefixLen(p *string) int {
	if p == nil {
		return 0
	}
	return len(strings.TrimSpace(*p))
}
