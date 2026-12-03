package money

import (
	"context"
	"slices"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/money/balance"
)

// UsageAccount is one customer's balance in a currency that usage moved.
type UsageAccount struct {
	Customer uuid.UUID
	Currency string
}

// ViewCapacities are many customers' capacities in one currency as views
// start from: GetAdmissionCapacity's for each, read without its writes or
// lock. A customer whose usage terms do not resolve is in failed alone.
func (s *MoneyService) ViewCapacities(ctx context.Context, q *gen.Queries, customers []uuid.UUID, currency string) (out map[uuid.UUID]AdmissionCapacity, failed map[uuid.UUID]error, err error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, nil, err
	}
	cur := normalizeCurrency(currency)
	balances, err := s.capacities(ctx, q, mid.UUID(), customers, cur)
	if err != nil {
		return nil, nil, err
	}
	out, failed = make(map[uuid.UUID]AdmissionCapacity, len(balances)), map[uuid.UUID]error{}
	for c, capacity := range balances {
		if capacity, err = s.usageAdmissionCapacity(ctx, q, billing.CustomerID(c), cur, capacity); err != nil {
			failed[c] = err
			continue
		}
		out[c] = capacity
	}
	return out, failed, nil
}

// capacities reads the customers' standings and their pending usage (the
// event store's, for the accounts queued for posting, in one read).
func (s *MoneyService) capacities(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, customers []uuid.UUID, currency string) (map[uuid.UUID]AdmissionCapacity, error) {
	out, queued, err := s.standings(ctx, q, merchantID, customers, currency)
	if err != nil {
		return nil, err
	}
	pending, err := s.pendingUsage(ctx, q, merchantID, currency, queued)
	if err != nil {
		return nil, err
	}
	for c, p := range pending {
		capacity := out[c]
		capacity.Pending = p
		out[c] = capacity
	}
	return out, nil
}

// standings reads what PostgreSQL holds of the customers' capacities: their
// balances, owed, credit settings and accrual, all of Standing but pending
// usage; and which are queued for posting, the only ones with any.
func (s *MoneyService) standings(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, customers []uuid.UUID, currency string) (map[uuid.UUID]AdmissionCapacity, []uuid.UUID, error) {
	rows, err := q.ListViewCapacities(ctx, gen.ListViewCapacitiesParams{MerchantID: merchantID, Currency: currency, CustomerIds: customers})
	if err != nil {
		return nil, nil, err
	}
	accrued, err := balance.Accrued(ctx, q, merchantID, currency, customers, s.now())
	if err != nil {
		return nil, nil, err
	}
	out := make(map[uuid.UUID]AdmissionCapacity, len(rows))
	var queued []uuid.UUID
	for _, r := range rows {
		out[r.CustomerID] = AdmissionCapacity{Balance: r.Balance, Accrued: accrued[r.CustomerID], BillingMode: r.BillingMode,
			CreditLimit: r.CreditLimitAmount, OutstandingOwed: r.OutstandingOwed}
		if r.Queued {
			queued = append(queued, r.CustomerID)
		}
	}
	return out, queued, nil
}

// FinishUsageActions checks the balances usage moved, in the transaction
// that moved them: their alerts, and whether what they owe and their pending
// usage reach the collection threshold.
func (s *MoneyService) FinishUsageActions(ctx context.Context, q *gen.Queries, changed []UsageAccount) error {
	if len(changed) == 0 {
		return nil
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return err
	}
	merchantID := mid.UUID()
	byCurrency := map[string][]uuid.UUID{}
	for _, a := range changed {
		if !slices.Contains(byCurrency[a.Currency], a.Customer) {
			byCurrency[a.Currency] = append(byCurrency[a.Currency], a.Customer)
		}
	}
	for _, currency := range slices.Sorted(func(yield func(string) bool) {
		for c := range byCurrency {
			if !yield(c) {
				return
			}
		}
	}) {
		customers := byCurrency[currency]
		slices.SortFunc(customers, compareUUID)
		accounts, err := q.ListUsageBalanceAccounts(ctx, gen.ListUsageBalanceAccountsParams{
			MerchantID: merchantID, Currency: currency, CustomerIds: customers,
		})
		if err != nil {
			return err
		}
		for _, customer := range accounts {
			if err := db.MarkBalanceChanged(ctx, q, merchantID, customer, currency); err != nil {
				return err
			}
		}
		_, billed, err := s.usageBillingConfig(ctx, currency)
		if err != nil {
			return err
		}
		if billed == nil {
			continue
		}
		balances, err := s.capacities(ctx, q, merchantID, customers, currency)
		if err != nil {
			return err
		}
		for _, c := range customers {
			if u := balances[c].Pending; u > 0 {
				if err := s.requestUsageBilling(ctx, q, c, currency, max(u-max(balances[c].Balance, 0), 0)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
