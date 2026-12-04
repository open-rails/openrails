package money

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/admissionstate"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
	"github.com/open-rails/openrails/internal/logx"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/money/balance"
)

// CustomerMoney is a customer's money: its balance in every currency it holds
// money, settings or debt in.
type CustomerMoney struct {
	Balances []billing.Balance
}

// CustomersMoney reads the named customers' money: their balances and
// accounts in one read each, then each balance's pending usage and
// accrual, and the run-out of each that a running charge draws.
func (s *MoneyService) CustomersMoney(ctx context.Context, customers []uuid.UUID) (map[uuid.UUID]*CustomerMoney, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("money service not initialized")
	}
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID]*CustomerMoney, len(customers))
	for _, id := range customers {
		out[id] = &CustomerMoney{Balances: []billing.Balance{}}
	}
	if len(customers) == 0 {
		return out, nil
	}
	// One snapshot: a posting between the balance and the pending usage would
	// count its usage in neither.
	err = s.db.ReadSnapshot(ctx, func(ctx context.Context, tx pgx.Tx) error {
		s, q := s.WithDatabase(s.db.NewWithPgxTx(tx)), gen.New(tx)
		type key struct {
			customer uuid.UUID
			currency string
		}
		rows := int32(len(customers) * len(catalog.Currencies())) // #nosec G115 -- customers is at most one page (MaxPageLimit), times the currency registry
		currencies, err := q.ListCustomersBalanceCurrencies(ctx, gen.ListCustomersBalanceCurrenciesParams{MerchantID: mid.UUID(), CustomerIds: customers, RowLimit: rows})
		if err != nil {
			return err
		}
		accounts, err := q.ListCustomersBalances(ctx, gen.ListCustomersBalancesParams{MerchantID: mid.UUID(), CustomerIds: customers, RowLimit: rows})
		if err != nil {
			return err
		}
		held, owed, hasBalance := map[key]int64{}, map[key]int64{}, map[key]bool{}
		for _, a := range accounts {
			k := key{a.CustomerID, a.Currency}
			held[k], owed[k], hasBalance[k] = a.Balance, max(a.Owed, 0), true
		}
		settings, err := q.ListCustomersMoneyAccounts(ctx, gen.ListCustomersMoneyAccountsParams{MerchantID: mid.UUID(), CustomerIds: customers, RowLimit: rows})
		if err != nil {
			return err
		}
		settingsByKey := map[key]gen.BillingMoneyAccount{}
		for _, row := range settings {
			settingsByKey[key{row.CustomerID, row.Currency}] = row
		}
		now := s.now()
		for _, c := range currencies {
			k := key{c.CustomerID, c.Currency}
			bal := &models.MoneyBalance{MerchantID: mid.UUID(), CustomerID: k.customer, Currency: k.currency, Balance: held[k], AsOf: now}
			if hasBalance[k] {
				row, err := balance.ReadUnposted(ctx, q, s, mid.UUID(), k.customer, k.currency, now, nil)
				if err != nil {
					return err
				}
				bal.Pending, bal.Accrued = row.Pending, row.Accrued
			}
			billingMode := BillingModePrepaid
			if !IsMerchantUnit(k.currency) {
				row, ok := settingsByKey[k]
				if !ok {
					row = gen.BillingMoneyAccount{MerchantID: mid.UUID(), CustomerID: k.customer, Currency: k.currency}
				}
				billingMode, err = s.usageAdmissionBillingMode(ctx, row)
				if err != nil {
					return err
				}
			}
			b, err := s.PublicBalance(ctx, bal, billing.BillingMode(billingMode), owed[k])
			if err != nil {
				return err
			}
			m := out[k.customer]
			m.Balances = append(m.Balances, *b)
		}
		return nil
	})
	return out, err
}

// BalanceLimits are the customer's built-in limit balance in each currency
// it holds a balance in, as admission sees it: capacity is the balance plus
// the credit line usage billing gives (none when prepaid), used what is spent
// for sure (what it owes, its pending usage and running charges' accrual),
// and held what live streams' holds claim in the admission store (none while
// it is out of reach). Display values: a billing policy's own cap is not
// applied.
func (s *MoneyService) BalanceLimits(ctx context.Context, q *gen.Queries, customer uuid.UUID) ([]billing.CustomerLimit, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return nil, err
	}
	accounts, err := q.ListCustomersBalances(ctx, gen.ListCustomersBalancesParams{MerchantID: mid.UUID(), CustomerIds: []uuid.UUID{customer}, RowLimit: int32(len(catalog.Currencies()))}) // #nosec G115 -- the currency registry
	if err != nil {
		return nil, err
	}
	now := s.now()
	held := s.balanceHeld(ctx, mid.UUID(), customer)
	out := []billing.CustomerLimit{}
	for _, a := range accounts {
		row, err := q.GetAdmissionCapacity(ctx, gen.GetAdmissionCapacityParams{MerchantID: mid.UUID(), CustomerID: customer, Currency: a.Currency})
		if err != nil {
			return nil, err
		}
		accrued, err := balance.Accrued(ctx, q, mid.UUID(), a.Currency, []uuid.UUID{customer}, now)
		if err != nil {
			return nil, err
		}
		pending, err := s.PendingUsage(ctx, q, mid.UUID(), customer, a.Currency)
		if err != nil {
			return nil, err
		}
		capacity, err := s.usageAdmissionCapacity(ctx, q, billing.CustomerID(customer), a.Currency, admissionCapacityFromRow(row, pending, accrued[customer]))
		if err != nil {
			return nil, err
		}
		line := billing.CustomerLimit{CustomerID: billing.CustomerID(customer), Limit: catalog.BalanceLimit, Unit: a.Currency,
			Capacity: capacity.Balance, Used: satAdd(capacity.OutstandingOwed, capacity.Unposted()), Held: held[a.Currency]}
		if capacity.BillingMode == BillingModeArrears && capacity.CreditLimit > 0 {
			line.Capacity += capacity.CreditLimit
		}
		line.Remaining = satAdd(satAdd(line.Capacity, -line.Used), -line.Held)
		out = append(out, line)
	}
	return out, nil
}

// balanceHeld is what live streams hold of each of the customer's balances,
// read from the admission store; empty without one or while it is out of
// reach.
func (s *MoneyService) balanceHeld(ctx context.Context, merchantID, customer uuid.UUID) map[string]int64 {
	out := map[string]int64{}
	if s.admission == nil {
		return out
	}
	read, err := s.admission.Read(ctx, s.now(), []admissionstate.ReadRequest{{Merchant: merchantID, Customer: customer}})
	if err != nil {
		if s.db.Log != nil {
			s.db.Log.WarnContext(ctx, "balance limits: the admission store is out of reach; holds read as none", logx.Err(err))
		}
		return out
	}
	for k, v := range read[0].Held {
		if k.Limit == catalog.BalanceLimit {
			out[k.Unit] = v
		}
	}
	return out
}
