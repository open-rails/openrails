package ledger

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
)

// spendBalanceThenOwedTx takes an admitted charge within an existing tx: in a
// merchant's unit the wallet (its grants in spending order, one spend
// transaction each), in a real currency nothing, and returns the rest as
// what the caller bills as owed on a usage invoice
// (usage.AddDraftAmounts), which moves the customer's receivable. It never
// re-gates: admission was the gate, and capture records reality, so the
// rest is owed even without a credit line. The caller has handled
// idempotency. Returns the amounts drawn from the wallet and left owed
// (either may be 0); applied is false when the wallet's draws replayed.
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
	// No wallet holds a real currency: all of it is owed.
	if !IsMerchantUnit(cur) {
		if _, err := lockCustomer(ctx, q, customer); err != nil {
			return 0, 0, false, err
		}
		if err := s.ensureSettingsRowTx(ctx, q, tenantID, customerID, cur, BillingModePrepaid, now); err != nil {
			return 0, 0, false, err
		}
		return 0, amount, false, nil
	}

	if _, err := s.lockBalance(ctx, q, customer, userID, cur); err != nil {
		return 0, 0, false, err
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
		spendable += grant.Available
	}
	fromBalance := min(amount, spendable)
	// A merchant's units are never owed: a caller buys on account or
	// forgives what the grants cannot take before it charges.
	if fromBalance < amount {
		return 0, 0, false, ErrInsufficientCredits
	}
	if fromBalance > 0 {
		_, balanceApplied, werr := s.withdrawBalanceAndBlocks(ctx, q, customer, userID, cur, key, fromBalance)
		if werr != nil {
			return 0, 0, false, werr
		}
		applied = balanceApplied
		balanceSpent = fromBalance
	}
	return balanceSpent, owed, applied, nil
}

// spendableUnits is what a customer's grants in a merchant's unit can take now,
// those live just before a posting's cut: what a charge in the unit forgives
// beyond it is never owed.
func (s *Service) spendableUnits(ctx context.Context, q *gen.Queries, merchantID, customer uuid.UUID, unit string) (int64, error) {
	grants, err := q.ListSpendableWalletGrants(ctx, gen.ListSpendableWalletGrantsParams{
		MerchantID: merchantID, CustomerID: customer, Currency: unit, AsOf: s.now(), LiveAt: s.grantsLiveAt(),
	})
	if err != nil {
		return 0, err
	}
	var spendable int64
	for _, grant := range grants {
		spendable = addSat(spendable, grant.Available)
	}
	return spendable, nil
}
