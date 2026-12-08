package allowances

import (
	"cmp"
	"context"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
)

// limitPrefix leads a merchant limit's allowance key: limit:<key>.
const limitPrefix = "limit:"

// LimitDefinition is the merchant's limit key as a definition named
// limit:<key>: a counter or rated-spend cap on period that refuses past its
// amount, with no levels, at the customer's own amount when it has one
// (Customer.OwnLimits). Its windows are every allowance's.
func LimitDefinition(key, meter, currency string, amount int64, period catalog.UsagePeriod) Definition {
	return Definition{Key: limitPrefix + key, Meter: meter, Currency: currency, Unit: cmp.Or(currency, MeterUnit(meter)), Amount: amount,
		Levels: []Level{}, UsagePeriod: period, Overage: catalog.OverageRefuse, Overrun: catalog.OverrunRequireEstimate}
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
		var amounts map[string]int64
		if err := models.FromJSONB(r.Limits, &amounts, "limits"); err != nil {
			return nil, err
		}
		for k, v := range amounts {
			out[r.CustomerID][k] = v
		}
	}
	return out, nil
}
