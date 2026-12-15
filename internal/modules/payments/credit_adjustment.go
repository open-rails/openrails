package payments

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/ledger"
)

// adjustPurchasedUnits runs in the settlement transaction under the customer's lock.
func (s *PaymentService) adjustPurchasedUnits(ctx context.Context, mid, original uuid.UUID, reversal *gen.BillingPayment) error {
	if StatusOf(reversal) != PaymentStatusSucceededValue || reversal.Amount >= 0 || reversal.DeletedAt != nil {
		return nil
	}
	q := s.db.Gen(ctx)
	grant, err := q.GetPurchasedWalletGrant(ctx, gen.GetPurchasedWalletGrantParams{MerchantID: mid, PaymentID: original})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if grant.PaidAmount <= 0 || grant.PaidCurrency == nil ||
		reversal.CustomerID != grant.CustomerID || reversal.Currency != *grant.PaidCurrency {
		return fmt.Errorf("settled reversal contradicts credit funding")
	}
	now := s.now()
	book := ledger.NewBook(q, mid, func() time.Time { return now })
	return book.ReclaimPurchasedCredit(ctx, grant)
}

// UnitsWithdrawn reports whether a reversal withdrew purchased credit.
func (s *PaymentService) UnitsWithdrawn(ctx context.Context, mid, reversal uuid.UUID) (bool, error) {
	return s.db.Gen(ctx).HasPurchasedCreditWithdrawal(ctx, gen.HasPurchasedCreditWithdrawalParams{MerchantID: mid, ReversalID: reversal})
}
