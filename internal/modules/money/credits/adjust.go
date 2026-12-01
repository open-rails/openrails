package credits

import (
	"context"
	"slices"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/money/ledger"
)

// AdjustDown withdraws up to amount from the purchase's lot and then from
// unpaid lots in spend order. Other purchases keep their balance.
// The caller owns the transaction, customer lock and the operation receipt.
func (l *Lots) AdjustDown(ctx context.Context, customer uuid.UUID, unit string, amount int64, preferred uuid.UUID, coord ledger.Coord) ([]gen.BillingLedgerTransfer, error) {
	if amount <= 0 {
		return nil, nil
	}
	now := l.now()
	if _, err := l.SettleRunningCharges(ctx, customer, unit, now); err != nil {
		return nil, err
	}
	live, err := l.q.ListSpendableCreditLots(ctx, gen.ListSpendableCreditLotsParams{
		MerchantID: l.merchant, CustomerID: customer, Currency: unit, AsOf: now,
	})
	if err != nil || len(live) == 0 {
		return nil, err
	}
	if i := slices.IndexFunc(live, func(row gen.ListSpendableCreditLotsRow) bool { return row.ID == preferred }); i > 0 {
		original := live[i]
		copy(live[1:i+1], live[:i])
		live[0] = original
	}
	from, err := l.money.EnsureCustomerBalance(ctx, customer, unit)
	if err != nil {
		return nil, err
	}
	balance, err := l.money.Balance(ctx, from)
	if err != nil {
		return nil, err
	}
	amount = min(amount, max(balance, 0))
	if amount == 0 {
		return nil, nil
	}
	to, err := l.money.EnsureSystemAccount(ctx, ledger.UnitsRemoved, unit)
	if err != nil {
		return nil, err
	}
	var legs []gen.BillingLedgerTransfer
	for _, lot := range live {
		if lot.ID != preferred {
			other, err := l.Get(ctx, lot.ID)
			if err != nil {
				return nil, err
			}
			if other.PaidAmount != nil {
				continue
			}
		}
		take := min(amount, lot.Available)
		leg, err := l.money.Apply(ctx, ledger.Transfer{Debit: from, Credit: to, Amount: take, Currency: unit,
			Type: ledger.CreditAdjustment, Coord: coord, CreditGrantID: &lot.ID, Customer: &customer})
		if err != nil {
			return nil, err
		}
		legs = append(legs, leg)
		amount -= take
		if amount == 0 {
			break
		}
	}
	return legs, nil
}
