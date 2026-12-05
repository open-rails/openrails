package allowances

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
)

// limitPrefix leads a merchant limit's allowance key: limit:<key>.
const limitPrefix = "limit:"

// Limits are the merchant's limits as definitions, each named
// limit:<key>: a counter or rated-spend cap that refuses past its amount,
// with no levels, at the customer's own amount when it has one
// (Customer.OwnLimits).
func Limits(limits []merchantconfig.Limit) []Definition {
	out := make([]Definition, 0, len(limits))
	for _, l := range limits {
		out = append(out, Definition{Key: limitPrefix + l.Key, Meter: l.Meter, Currency: l.Currency,
			Unit: cmp.Or(l.Currency, MeterUnit(l.Meter)), Amount: l.Amount, Levels: []Level{}, UsagePeriod: l.UsagePeriod,
			Overage: catalog.OverageRefuse, Overrun: catalog.OverrunRequireEstimate})
	}
	return out
}

// WithLimits are defs and the merchant's limits.
func WithLimits(defs []Definition, limits []merchantconfig.Limit) []Definition {
	return append(slices.Clip(defs), Limits(limits)...)
}

// MerchantLimit is the merchant's limit key d is, if it is one.
func (d Definition) MerchantLimit() (string, bool) {
	return strings.CutPrefix(d.Key, limitPrefix)
}

// LoadOwnLimits reads, in one statement, the customers' own amounts on the
// merchant's limits, by limit key; each customer listed.
func LoadOwnLimits(ctx context.Context, q *gen.Queries, merchant uuid.UUID, customers []uuid.UUID) (map[uuid.UUID]map[string]int64, error) {
	out := make(map[uuid.UUID]map[string]int64, len(customers))
	for _, c := range customers {
		out[c] = map[string]int64{}
	}
	if len(customers) == 0 {
		return out, nil
	}
	rows, err := q.ListCustomerLimits(ctx, gen.ListCustomerLimitsParams{MerchantID: merchant, CustomerIds: customers})
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		out[r.CustomerID][r.LimitKey] = r.Amount
	}
	return out, nil
}
