package ledger

import (
	"context"
	"fmt"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
)

// spendBalanceThenOwedTx takes an admitted charge within an existing tx: the
// wallet's live grants first, in spending order, one spend transaction each.
// In a real currency the rest is owed, which the caller bills on a usage
// invoice (usage.AddDraftAmounts); in a merchant's unit, never owed, it is
// the wallet's overdraft, which the grants live now (a later window's) and
// then its next grants settle. It never re-gates:
// admission was the gate, and capture records reality. The caller has
// handled idempotency. Returns the amounts drawn from the wallet and left
// owed (either may be 0); applied is false when the wallet's draws replayed.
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
	if _, err := lockCustomer(ctx, q, customer); err != nil {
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
				MerchantID: tenantID, CustomerID: customerID, Currency: cur, Amount: remainder, Now: now,
			}); err != nil {
				return 0, 0, false, fmt.Errorf("spend: overdraw %s: %w", cur, err)
			}
			// Grants live now but not when the usage was drawn (a later
			// window's) settle it at once.
			if _, err := NewBook(q, tenantID, s.now).SettleOverdraft(ctx, customerID, cur, key.Coord().SourceID); err != nil {
				return 0, 0, false, err
			}
		} else {
			owed = remainder
		}
	}
	return balanceSpent, owed, applied, nil
}
