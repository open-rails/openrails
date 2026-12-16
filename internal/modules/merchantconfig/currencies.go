package merchantconfig

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/shared/apperr"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
)

// NormalizeCurrencies validates the merchant's own units and returns its
// currency registry: OpenRails' with them.
func NormalizeCurrencies(in []billing.PricingUnit) (currency.Registry, error) {
	units := make([]currency.Units, 0, len(in))
	for i, c := range in {
		u, err := currency.Unit(string(c.Code), c.Name, c.Symbol, c.Scale)
		if err != nil {
			return currency.Registry{}, fmt.Errorf("pricing_units[%d]: %w", i, err)
		}
		units = append(units, u)
	}
	registry, err := currency.NewRegistry(units)
	if err != nil {
		return currency.Registry{}, fmt.Errorf("pricing_units: %w", err)
	}
	return registry, nil
}

// Currencies are a registry's units as the wire shows them, in code order.
func Currencies(r currency.Registry) []billing.PricingUnit {
	units := r.Units()
	out := make([]billing.PricingUnit, 0, len(units))
	for _, u := range units {
		out = append(out, billing.PricingUnit{Code: catalog.Currency(u.Code), Name: u.Name, Symbol: u.Symbol, Scale: u.Decimals})
	}
	return out
}

// UnitsDoc names, among a merchant's refused documents, the units a loaded
// document removed or rescaled while something counts them: their previous
// declaration keeps serving.
const UnitsDoc = "pricing_units"

// UnitsInUse are the merchant's units something counts: a balance, a price, a
// product's credit or a rate card.
func UnitsInUse(ctx context.Context, q *gen.Queries, merchant uuid.UUID) ([]string, error) {
	return q.ListMerchantUnitsInUse(ctx, gen.ListMerchantUnitsInUseParams{MerchantID: merchant, Registry: moneyutil.CurrencyCodes()})
}

// CountedScales are the scales the merchant's units' grants were written at,
// by code. A unit only prices name, with no grant yet, has none.
func CountedScales(ctx context.Context, q *gen.Queries, merchant uuid.UUID) (map[string]int, error) {
	rows, err := q.ListGrantUnitScales(ctx, gen.ListGrantUnitScalesParams{MerchantID: merchant, Registry: moneyutil.CurrencyCodes()})
	out := make(map[string]int, len(rows))
	for _, r := range rows {
		out[r.Unit] = int(r.Scale)
	}
	return out, err
}

// WithCountedUnits is reg with each unit the merchant's grants were written
// in that reg does not declare, at the scale they were written at: a stored
// amount means what its scale says, declared or not, as for a restored
// merchant before its declaration is bound.
func WithCountedUnits(ctx context.Context, q *gen.Queries, merchant uuid.UUID, reg currency.Registry) (currency.Registry, error) {
	counted, err := CountedScales(ctx, q, merchant)
	if err != nil {
		return reg, err
	}
	units := reg.Units()
	for _, code := range slices.Sorted(maps.Keys(counted)) {
		if _, ok := reg.Lookup(code); ok {
			continue
		}
		u, err := currency.Unit(code, code, "", counted[code])
		if err != nil {
			return reg, err
		}
		units = append(units, u)
	}
	if len(units) == len(reg.Units()) {
		return reg, nil
	}
	return currency.NewRegistry(units)
}

// ChangedUnits are the units held declares that next removes or rescales.
func ChangedUnits(held []billing.PricingUnit, next currency.Registry) []string {
	var out []string
	for _, u := range held {
		code := strings.ToUpper(strings.TrimSpace(string(u.Code)))
		if kept, ok := next.Unit(code); !ok || kept.Decimals != u.Scale {
			out = append(out, code)
		}
	}
	return out
}

// KeepCountedUnits keeps, in a loaded document, each unit in use as it is
// counted, and answers why; "" when the document keeps every one. A unit the
// merchant's grants hold (counted, by code) keeps its recorded scale, so a
// restart is no way around it, and one the document drops keeps serving at
// it, named by its code: configuration is authored in a file or Vault, but a
// unit's scale is what its stored amounts mean, evidence its grants supply. Another unit in use keeps the declaration served before
// (previous), and one no declaration served is named alone.
func KeepCountedUnits(inUse []string, counted map[string]int, previous []billing.PricingUnit, doc *billing.MerchantSettings) string {
	served := map[string]billing.PricingUnit{}
	for _, u := range previous {
		served[strings.ToUpper(string(u.Code))] = u
	}
	currencies := slices.Clone(doc.PricingUnits)
	declared := map[string]int{}
	for i, u := range currencies {
		declared[strings.ToUpper(string(u.Code))] = i
	}
	var why []string
	for _, code := range inUse {
		i, ok := declared[code]
		old, kept := served[code]
		scale, recorded := counted[code]
		if recorded {
			// The served declaration names and shows the unit; the book's
			// scale is what its amounts were written at.
			if !kept || old.Scale != scale {
				old, kept = billing.PricingUnit{Code: catalog.Currency(code), Name: code, Scale: scale}, true
				if ok {
					old.Name, old.Symbol = currencies[i].Name, currencies[i].Symbol
				}
			}
		}
		switch {
		case ok && (!kept || currencies[i].Scale == old.Scale):
		case ok:
			currencies[i] = old
			why = append(why, code+" rescaled")
		case kept:
			currencies = append(currencies, old)
			why = append(why, code+" removed")
		default:
			why = append(why, code+" undeclared")
		}
	}
	if len(why) == 0 {
		return ""
	}
	doc.PricingUnits = currencies
	return "units that balances, prices, credit or rate cards count keep their declaration (" + strings.Join(why, ", ") + "); declare them as they were"
}

// refuseUnits refuses (merchant_unit_unsupported) settings that name one of
// the merchant's units where they take money: usage billing and its arrears,
// billing policies, spend limits, PSP routing and amount-due lines.
func refuseUnits(in billing.MerchantSettings, r currency.Registry) error {
	var fields []string
	var codes []catalog.Currency
	add := func(field string, code catalog.Currency) {
		fields, codes = append(fields, field), append(codes, code)
	}
	if in.UsageBilling != nil {
		for i, c := range in.UsageBilling.Currencies {
			add(fmt.Sprintf("usage_billing.currencies[%d].currency", i), c.Currency)
		}
	}
	if in.PSPRouting != nil {
		for i, rule := range *in.PSPRouting {
			add(fmt.Sprintf("psp_routing[%d].match.currency", i), rule.Match.Currency)
		}
	}
	if in.PaymentFailover != nil {
		for i, rule := range in.PaymentFailover.Rules {
			add(fmt.Sprintf("payment_failover.rules[%d].match.currency", i), rule.Match.Currency)
		}
	}
	if in.BalanceNotices != nil {
		// Low-balance lines are a wallet's, so in a unit; amount-due lines
		// take money.
		for i, line := range in.BalanceNotices.DueAmounts {
			add(fmt.Sprintf("balance_notices.due_amounts[%d].currency", i), line.Currency)
		}
	}
	for i, code := range codes {
		if code == "" {
			continue
		}
		if _, err := r.Money(string(code)); errors.Is(err, currency.ErrMerchantUnit) {
			return UnitRefusal(fields[i], err)
		}
	}
	return nil
}

// UnitRefusal is merchant_unit_unsupported for param, whose currency err
// found to be one of the merchant's units.
func UnitRefusal(param string, err error) error {
	return apperr.New(http.StatusBadRequest, billing.CodeMerchantUnitUnsupported,
		fmt.Sprintf("%s: %v; it takes a currency from OpenRails' registry", param, err)).WithParam(param)
}

// StoredRegistry is merchantID's registry as q's process reads its
// configuration now (db.MerchantConfigOf): OpenRails' currencies alone when
// none is bound.
func StoredRegistry(ctx context.Context, q *gen.Queries, merchantID uuid.UUID) (currency.Registry, error) {
	config := db.MerchantConfigOf(q)
	if config == nil {
		return currency.Registry{}, nil
	}
	declared, err := config.StoredCurrencies(ctx, billing.MerchantID(merchantID))
	if err != nil {
		return currency.Registry{}, fmt.Errorf("read the merchant's units: %w", err)
	}
	return NormalizeCurrencies(declared)
}
