package ledger

import (
	"context"
	"fmt"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
)

// spendBalanceThenOwedTx takes an admitted usage charge within an existing tx.
// For both ISO registry currencies and merchant virtual units, it draws live
// closed-loop billing credit grants first in spending order (priority ASC,
// expires_at ASC NULLS LAST, created_at ASC, id ASC). For registry currencies,
// any remainder beyond live grants is returned as owed so the caller bills it
// on the usage invoice (moving receivables.amount_due). For virtual units,
// which are never owed on a receivable, any async overrun beyond live grants
// is recorded in wallets.overdraft and cleared by future grants or price drops.
// It never re-gates: admission was the gate, and posting records reality.
func (s *Service) spendBalanceThenOwedTx(
	ctx context.Context, q *gen.Queries, customer billing.CustomerID,
	userID, currency string, key IdempotencyKey, amount int64,
) (balanceSpent, owed int64, applied bool, err error) {
	if amount <= 0 {
		return 0, 0, false, fmt.Errorf("amount must be positive")
	}
	// Every movement below carries this key. The wallet never mints a key
	// for a caller: a fresh one would make every replay draw again.
	if key.IsZero() {
		return 0, 0, false, fmt.Errorf("spend: idempotency key required")
	}
	now := s.now()
	cur := normalizeCurrency(currency)
	tid, err := merchant.Require(ctx)
	if err != nil {
		return 0, 0, false, err
	}
	tenantID := tid.UUID()
	customerID := customer.UUID()
	if _, err := s.lockBalance(ctx, q, customer, userID, cur); err != nil {
		return 0, 0, false, err
	}
	if !IsMerchantUnit(cur) {
		if err := s.ensureSettingsRowTx(ctx, q, tenantID, customerID, cur, BillingModePrepaid, now); err != nil {
			return 0, 0, false, err
		}
	}

	// The wallet holds a lapsed grant until its expiry posts, and a spend
	// never draws it: the live grants are what it takes, whatever else is
	// pending.
	grants, lerr := q.ListSpendableWalletGrants(ctx, gen.ListSpendableWalletGrantsParams{
		MerchantID: tenantID, CustomerID: customerID, Currency: cur, AsOf: now, LiveAt: s.grantsLiveAt(),
	})
	if lerr != nil {
		return 0, 0, false, lerr
	}
	var spendable int64
	for _, grant := range grants {
		spendable = addSat(spendable, grant.Available)
	}
	fromBalance := min(amount, spendable)
	if fromBalance > 0 {
		_, balanceApplied, werr := s.withdrawBalanceAndBlocks(ctx, q, customer, userID, cur, key, fromBalance)
		if werr != nil {
			return 0, 0, false, werr
		}
		applied = balanceApplied
		balanceSpent = fromBalance
	}
	remainder := amount - fromBalance
	if remainder > 0 {
		if IsMerchantUnit(cur) {
			if _, err := q.AddWalletOverdraft(ctx, gen.AddWalletOverdraftParams{
				MerchantID: tenantID, CustomerID: customerID, Currency: cur, Amount: remainder,
			}); err != nil {
				return 0, 0, false, fmt.Errorf("record virtual-unit overdraft: %w", err)
			}
		} else {
			owed = remainder
		}
	}
	return balanceSpent, owed, applied, nil
}
