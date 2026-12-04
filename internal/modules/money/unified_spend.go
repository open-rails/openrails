package money

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/money/balance"
)

// Unified credit-line model. An account spends prepaid balance first, then
// accrues owed up to its admin-set credit_limit_amount.
// Prepay-only = credit limit 0; arrears = explicit credit line.

// spendBalanceThenOwedTx debits amount within an existing tx: prepaid balance
// first (wallet grants in spend order, one spend transaction each), any remainder
// accrued as owed_accrual transactions, one per usage invoice line. The caller
// has locked the balance row and handled idempotency. Returns the amounts
// drawn from balance and accrued to owed (either may be 0).
//
// preAuthorized selects the gating contract:
//   - false: the remainder is gated by the credit line; a customer
//     without one, or a spend past it, gets ErrInsufficientCredits and nothing
//     is debited.
//   - true (capture of an admitted request): never re-gates; the remainder is
//     recorded as owed/overdraft even without a credit line. Admission was the
//     gate; capture records reality.
func (s *MoneyService) spendBalanceThenOwedTx(
	ctx context.Context, q *gen.Queries, customer billing.CustomerID,
	userID, currency string, key IdempotencyKey, amount int64, preAuthorized bool,
) (balanceSpent, owedAccrued int64, applied bool, err error) {
	if amount <= 0 {
		return 0, 0, false, fmt.Errorf("amount must be positive")
	}
	// Every movement below carries this key. The balance never mints a key
	// for a caller: a fresh one would make every replay accrue again.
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
	// The balance holds a lapsed grant until its expiry posts, and a
	// spend never draws it: cap the balance leg at the live grants.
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
	if available > spendable || preAuthorized && IsMerchantUnit(cur) {
		available = spendable
	}
	fromBalance := amount
	if fromBalance > available {
		fromBalance = available
	}
	fromOwed := amount - fromBalance

	// A merchant's units are prepaid, never owed: a caller forgives what the
	// grants cannot take before it charges (spendableUnits).
	if fromOwed > 0 && IsMerchantUnit(cur) {
		return 0, 0, false, ErrInsufficientCredits
	}

	if fromOwed > 0 {
		if preAuthorized {
			// Pre-authorized capture never re-gates: the remainder becomes
			// owed/overdraft regardless of the credit line. An involuntary
			// overdraft leaves a prepaid customer prepaid: the owed blocks new
			// holds until funding repays it.
			if err := s.ensureSettingsRowTx(ctx, q, tenantID, customerID, cur, BillingModePrepaid, now); err != nil {
				return 0, 0, false, err
			}
		} else {
			// Immediate spend: the remainder can only go to owed when the account
			// has a credit line, and only up to that line. An account no
			// settings write chose a mode for is prepaid unless usage terms
			// extend it credit.
			settingsRow, serr := q.LockMoneyAccount(ctx, gen.LockMoneyAccountParams{
				MerchantID: tenantID, CustomerID: customerID, Currency: cur,
			})
			if serr != nil && !errors.Is(serr, pgx.ErrNoRows) {
				return 0, 0, false, serr
			}
			capacity, err := s.usageAdmissionCapacity(ctx, q, customer, cur, AdmissionCapacity{BillingMode: billingMode(settingsRow), CreditLimit: ownCreditLimit(settingsRow)})
			if err != nil {
				return 0, 0, false, err
			}
			if capacity.BillingMode != BillingModeArrears || capacity.CreditLimit <= 0 {
				return 0, 0, false, ErrInsufficientCredits
			}
			exposure, err := s.balances(q, tenantID).Owed(ctx, customerID, cur)
			if err != nil {
				return 0, 0, false, err
			}
			if fromOwed > capacity.CreditLimit-max(exposure, 0) {
				return 0, 0, false, ErrInsufficientCredits
			}

		}
	}

	if fromBalance > 0 {
		_, balanceApplied, werr := s.withdrawBalanceAndBlocks(ctx, q, customer, userID, cur, key, fromBalance)
		if werr != nil {
			return 0, 0, false, werr
		}
		applied = applied || balanceApplied
		balanceSpent = fromBalance
	}

	if fromOwed > 0 {
		// Usage revenue is read from the accruals, dated as each accrued.
		for _, p := range s.owedParts(key, fromOwed) {
			_, owedApplied, aerr := s.balances(q, tenantID).Accrue(ctx, customerID, cur, p.amount, p.coord, p.billed)
			if aerr != nil {
				return 0, 0, false, aerr
			}
			applied = applied || owedApplied
		}
		if err := s.queueUsageBilling(ctx, q, customerID, cur); err != nil {
			return 0, 0, false, err
		}
		owedAccrued = fromOwed
	}

	return balanceSpent, owedAccrued, applied, nil
}

// owedPart is one owed accrual a spend leaves for its usage invoice.
type owedPart struct {
	coord  balance.Coord
	amount int64
	billed balance.Billed
}

// owedParts split what a spend left owed into its accruals: one at the
// spend's key, billed as its source, or one per share of a posting (a
// period's meter, its running charges), each dated and named on the
// posting's usage invoice as its share says.
func (s *MoneyService) owedParts(key IdempotencyKey, owed int64) []owedPart {
	if s.posting == nil || len(s.posting.owed) == 0 {
		return []owedPart{{coord: key.Coord(), amount: owed}}
	}
	weights := make([]int64, len(s.posting.owed))
	for i, o := range s.posting.owed {
		weights[i] = o.weight
	}
	var out []owedPart
	for i, amount := range share(owed, weights) {
		if amount == 0 {
			continue
		}
		o := s.posting.owed[i]
		coord := key.Coord()
		coord.SourceID += "/" + o.source + "@" + o.from.UTC().Format(time.RFC3339Nano)
		invoice := s.posting.invoice
		out = append(out, owedPart{coord: coord, amount: amount, billed: balance.Billed{Invoice: &invoice, Line: o.source, At: o.at}})
	}
	return out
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
