package ledger

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/invoices/usage"
	"github.com/open-rails/openrails/internal/modules/merchantconfig"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// onAccount is what a customer may buy of a merchant's unit on account: its
// billing policy's currency, one unit's list price there (native units of
// that currency per whole unit), the unit's scale, and the units (native)
// what is left of its credit line there buys.
type onAccount struct {
	currency string
	price    int64
	scale    int
	units    int64
}

// unitOnAccount is what the customer may buy of unit on account: in its
// billing policy's currency, at the unit's list price there, up to what its
// credit line there has left. Without a policy currency, a list price in it
// or a line left, it buys nothing: what the wallet cannot pay is forgiven.
func (s *Service) unitOnAccount(ctx context.Context, q *gen.Queries, merchantID, customer uuid.UUID, unit string) (onAccount, error) {
	settings, err := merchantconfig.NewStore(s.db).Settings(ctx)
	if err != nil {
		return onAccount{}, err
	}
	tier, err := trustTier(ctx, q, settings, merchantID, customer, unit)
	if err != nil {
		return onAccount{}, err
	}
	held, err := settings.HeldEntitlements(ctx, q, merchantID, []uuid.UUID{customer}, s.now())
	if err != nil {
		return onAccount{}, err
	}
	currency := strings.ToUpper(settings.Policy.For(tier, merchantconfig.Holds(held, customer)).PolicyCurrency)
	if currency == "" || IsMerchantUnit(currency) {
		return onAccount{}, nil
	}
	price, ok, err := unitListPrice(ctx, q, merchantID, unit, currency)
	if err != nil || !ok {
		return onAccount{}, err
	}
	receivable, err := q.GetReceivable(ctx, gen.GetReceivableParams{MerchantID: merchantID, CustomerID: customer, Currency: currency})
	if errors.Is(err, pgx.ErrNoRows) {
		receivable = gen.BillingReceivable{MerchantID: merchantID, CustomerID: customer, Currency: currency}
	} else if err != nil {
		return onAccount{}, err
	}
	capacity, err := s.usageAdmissionCapacity(ctx, q, billing.CustomerID(customer), currency,
		AdmissionCapacity{BillingMode: billingMode(receivable), CreditLimit: ownCreditLimit(receivable), OutstandingOwed: receivable.AmountDue})
	if err != nil {
		return onAccount{}, err
	}
	// One line per policy currency: what its own usage has not posted and
	// every other unit's shortfall priced in it already take part of it.
	unposted, err := s.unpostedIn(ctx, q, merchantID, customer, currency)
	if err != nil {
		return onAccount{}, err
	}
	others, err := s.unitShortfallsIn(ctx, q, merchantID, customer, currency, unit)
	if err != nil {
		return onAccount{}, err
	}
	scale, err := UnitScaleOf(ctx, q, merchantID, unit)
	if err != nil {
		return onAccount{}, err
	}
	out := onAccount{currency: currency, price: price, scale: scale}
	line := capacity.CreditLine() - unposted - others
	if line <= 0 {
		return out, nil
	}
	units := new(big.Int).Mul(big.NewInt(line), new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(scale)), nil))
	units.Quo(units, big.NewInt(price))
	if !units.IsInt64() {
		return out, fmt.Errorf("ledger: %s on account overflows", unit)
	}
	out.units = units.Int64()
	return out, nil
}

// cost is what n native units cost at the list price, rounded up to the
// currency's native unit: never more than the line that bought them.
func (o onAccount) cost(n int64) int64 {
	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(o.scale)), nil)
	c := new(big.Int).Mul(big.NewInt(n), big.NewInt(o.price))
	c.Add(c, new(big.Int).Sub(scale, big.NewInt(1)))
	return c.Quo(c, scale).Int64()
}

// unitListPrice is one whole unit's list price in currency: the unit_price
// of its pay-any-amount product there (one at most), in native units.
func unitListPrice(ctx context.Context, q *gen.Queries, merchantID uuid.UUID, unit, currency string) (int64, bool, error) {
	rows, err := q.ListUnitListPrices(ctx, merchantID)
	if err != nil {
		return 0, false, err
	}
	for _, r := range rows {
		if r.Unit != unit {
			continue
		}
		if strings.EqualFold(r.PriceCurrency, currency) && r.Price > 0 {
			return r.Price, true, nil
		}
	}
	return 0, false, nil
}

// unitsOnAccountSource is the usage invoice line of units bought on account.
func unitsOnAccountSource(unit string) string { return "units:" + unit }

// buyOnAccount sells n units of a's unit to its customer on account, for a
// posting that needs them: their cost, at the list price, is a line on the
// customer's usage invoice in the policy currency (opened when none is),
// owed there, and the units a grant paid by that line, which the posting
// spends.
func (s *Service) buyOnAccount(ctx context.Context, q *gen.Queries, a *usageAccount, o onAccount, n int64, coord Coord) error {
	cost := o.cost(n)
	b, err := s.lockUsageDraft(ctx, q, a.merchant, a.customer, o.currency)
	if err != nil {
		return err
	}
	if b.draft == nil {
		start, end, _, err := s.draftPeriod(ctx, q, b, pendingUsage{}, b.now)
		if err != nil {
			return err
		}
		if err := s.openDraftFor(ctx, q, b, start, end); err != nil {
			return err
		}
	}
	line := uuidutil.NewV7()
	description := fmt.Sprintf("%s %s on account", decimal(n, o.scale), a.currency)
	if err := q.AddUsageUnitsLine(ctx, gen.AddUsageUnitsLineParams{MerchantID: a.merchant, ID: line, InvoiceID: b.draft.ID, CustomerID: a.customer,
		Description: description, Source: unitsOnAccountSource(a.currency), Amount: cost, Now: a.now}); err != nil {
		return err
	}
	if _, err := usage.AddDraftAmounts(ctx, s.db.InTx(q), a.merchant, b.draft.ID, cost, cost, a.now); err != nil {
		return err
	}
	// Live for the posting that needs it, which draws grants live before its
	// usage's instant.
	effective := a.now
	if live := s.grantsLiveAt(); live != nil && live.Before(effective) {
		effective = *live
	}
	if _, err := NewBook(q, a.merchant, func() time.Time { return a.now }).Issue(ctx, Issue{
		Customer: a.customer, Currency: a.currency, Amount: n, Funding: Purchase, PaidAmount: cost, PaidCurrency: &o.currency,
		Source: "on_account", SourceID: coord.SourceID, Invoker: a.customer.String(), InvoiceLine: &line, Description: &description, EffectiveAt: effective,
	}); err != nil {
		return err
	}
	return s.queueUsageBilling(ctx, q, a.customer, o.currency)
}

// decimal is n native units at scale, written in whole units.
func decimal(n int64, scale int) string {
	return new(big.Rat).SetFrac(big.NewInt(n), new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(scale)), nil)).FloatString(scale)
}

// unpostedIn is what a customer's usage and running charges in a real
// currency have not posted yet.
func (s *Service) unpostedIn(ctx context.Context, q *gen.Queries, merchantID, customer uuid.UUID, currency string) (int64, error) {
	pending, err := s.PendingUsage(ctx, q, merchantID, customer, currency)
	if err != nil {
		return 0, err
	}
	accrued, err := Accrued(ctx, q, merchantID, currency, []uuid.UUID{customer}, s.now())
	if err != nil {
		return 0, err
	}
	return satAdd(pending, accrued[customer]), nil
}

// unitShortfallsIn is what the customer's unposted usage in its units, but
// except, would buy on account in currency beyond their wallets, priced at
// each unit's list price there: the part of currency's line they hold.
func (s *Service) unitShortfallsIn(ctx context.Context, q *gen.Queries, merchantID, customer uuid.UUID, currency, except string) (int64, error) {
	units, err := q.ListCustomerUnitUsageAccounts(ctx, gen.ListCustomerUnitUsageAccountsParams{MerchantID: merchantID, CustomerID: customer})
	if err != nil {
		return 0, err
	}
	var total int64
	for _, u := range units {
		if u == except || !IsMerchantUnit(u) {
			continue
		}
		price, ok, err := unitListPrice(ctx, q, merchantID, u, currency)
		if err != nil || !ok {
			if err != nil {
				return 0, err
			}
			continue
		}
		unposted, err := s.unpostedIn(ctx, q, merchantID, customer, u)
		if err != nil {
			return 0, err
		}
		spendable, err := s.spendableUnits(ctx, q, merchantID, customer, u)
		if err != nil {
			return 0, err
		}
		if short := unposted - spendable; short > 0 {
			scale, err := UnitScaleOf(ctx, q, merchantID, u)
			if err != nil {
				return 0, err
			}
			total = satAdd(total, onAccount{currency: currency, price: price, scale: scale}.cost(short))
		}
	}
	return total, nil
}
