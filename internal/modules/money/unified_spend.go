package money

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
)

// spendBalanceThenOwedTx takes an admitted charge within an existing tx: the
// wallet first (its grants in spending order, one spend transaction each),
// and returns the rest as what the caller bills as owed on a usage invoice
// (usage.AddDraftAmounts), which moves the customer's receivable. It never
// re-gates: admission was the gate, and capture records reality, so the
// rest is owed even without a credit line. The caller has handled
// idempotency. Returns the amounts drawn from the wallet and left owed
// (either may be 0); applied is false when the wallet's draws replayed.
func (s *MoneyService) spendBalanceThenOwedTx(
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

	bal, err := s.lockBalance(ctx, q, customer, userID, cur)
	if err != nil {
		return 0, 0, false, err
	}
	available := max(s.spendable(bal), 0)
	// The wallet holds a lapsed grant until its expiry posts, and a spend
	// never draws it: cap the wallet leg at the live grants.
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
	// Admitted usage in a merchant's unit takes what the grants hold, whatever
	// else is pending: it is never owed.
	if available > spendable || IsMerchantUnit(cur) {
		available = spendable
	}
	fromBalance := min(amount, available)
	owed = amount - fromBalance

	// A merchant's units are prepaid, never owed: a caller forgives what the
	// grants cannot take before it charges (spendableUnits).
	if owed > 0 && IsMerchantUnit(cur) {
		return 0, 0, false, ErrInsufficientCredits
	}
	if owed > 0 {
		// An involuntary overdraft leaves a prepaid customer prepaid: what it
		// owes blocks new holds until it is paid.
		if err := s.ensureSettingsRowTx(ctx, q, tenantID, customerID, cur, BillingModePrepaid, now); err != nil {
			return 0, 0, false, err
		}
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
func (s *MoneyService) spendableUnits(ctx context.Context, q *gen.Queries, merchantID, customer uuid.UUID, unit string) (int64, error) {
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
