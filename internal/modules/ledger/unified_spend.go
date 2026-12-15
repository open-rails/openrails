package ledger

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
)

// spendBalanceThenOwedAllocationsTx takes a multi-line admitted charge within
// an existing tx: the wallet's live grants matching each allocation's scope
// first, in waterfall order, posting at most one spend transaction per grant
// under key. In a real currency the uncovered remainder is owed, which the
// caller bills on a usage invoice (usage.AddDraftAmounts); in a merchant's
// unit, never owed, it is the wallet's overdraft, which the grants live now (a
// later window's) and then its next grants settle. It never re-gates:
// admission was the gate, and capture records reality. Returns the exact
// per-allocation drawdown plan, what was left owed, and whether new wallet
// draws were posted (false on replay or zero draw).
func (s *Service) spendBalanceThenOwedAllocationsTx(
	ctx context.Context, q *gen.Queries, customer billing.CustomerID,
	userID, currency string, key IdempotencyKey, allocations []ScopedAllocation,
) (plan ScopedDrawPlan, owed int64, applied bool, err error) {
	plan.Credited = make([]int64, len(allocations))
	var totalNeed int64
	for _, a := range allocations {
		if a.Amount < 0 {
			return plan, 0, false, fmt.Errorf("allocation amount must be nonnegative")
		}
		totalNeed = addSat(totalNeed, a.Amount)
	}
	if totalNeed <= 0 {
		return plan, 0, false, nil
	}
	// Every movement below carries this key. The wallet never mints a key
	// for a caller: a fresh one would make every replay draw again.
	if key.IsZero() {
		return plan, 0, false, fmt.Errorf("spend: idempotency key required")
	}
	now := s.now()
	cur := normalizeCurrency(currency)
	tid, err := merchant.Require(ctx)
	if err != nil {
		return plan, 0, false, err
	}
	tenantID := tid.UUID()
	customerID := customer.UUID()
	if _, err := lockCustomer(ctx, q, customer); err != nil {
		return plan, 0, false, err
	}
	if !IsMerchantUnit(cur) {
		if err := s.ensureSettingsRowTx(ctx, q, tenantID, customerID, cur, BillingModePrepaid, now); err != nil {
			return plan, 0, false, err
		}
	}

	var invoice *uuid.UUID
	if s.posting != nil && s.posting.invoice != uuid.Nil {
		id := s.posting.invoice
		invoice = &id
	}
	plan, applied, err = s.walletGrants(q, tenantID).SpendAllocations(ctx, customerID, cur, allocations, userID, "", key.Coord(), invoice)
	if err != nil {
		return plan, 0, false, err
	}
	remainder := totalNeed - plan.Total
	if remainder > 0 {
		if IsMerchantUnit(cur) {
			if _, err := q.AddWalletOverdraft(ctx, gen.AddWalletOverdraftParams{
				MerchantID: tenantID, CustomerID: customerID, Currency: cur, Amount: remainder, Now: now,
			}); err != nil {
				return plan, 0, false, fmt.Errorf("spend: overdraw %s: %w", cur, err)
			}
			// Grants live now but not when the usage was drawn (a later
			// window's) settle it at once.
			if _, err := NewBook(q, tenantID, s.now).SettleOverdraft(ctx, customerID, cur, key.Coord().SourceID); err != nil {
				return plan, 0, false, err
			}
		} else {
			owed = remainder
		}
	}
	return plan, owed, applied, nil
}
