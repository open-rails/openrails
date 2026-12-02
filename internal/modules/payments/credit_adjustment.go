package payments

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/big"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/money/balance"
)

// adjustPurchasedUnits is the credit effect of a settled payment debit, in
// the transaction that settled it (syncReversals runs once per reversal):
// the units withdrawn are the balance log's refund rows naming the
// reversal. The refund already holds the customer's lock.
func (s *PaymentService) adjustPurchasedUnits(ctx context.Context, mid, original, reversalID uuid.UUID) error {
	q := s.db.Gen(ctx)
	reversal, err := q.GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: mid, ID: reversalID})
	if err != nil || reversal.Status == nil || *reversal.Status != "succeeded" || reversal.Amount >= 0 || reversal.DeletedAt != nil {
		return err
	}
	grant, err := q.GetPurchasedCreditGrant(ctx, gen.GetPurchasedCreditGrantParams{MerchantID: mid, PaymentID: original})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if grant.PaidAmount == nil || *grant.PaidAmount <= 0 || grant.PaidCurrency == nil ||
		reversal.CustomerID != grant.CustomerID || reversal.Currency != *grant.PaidCurrency ||
		reversal.RefundedPaymentID == nil || *reversal.RefundedPaymentID != original || reversal.Amount == math.MinInt64 {
		return fmt.Errorf("settled reversal contradicts credit funding")
	}
	paid := *grant.PaidAmount
	before, err := q.PreviousCreditReversalCash(ctx, gen.PreviousCreditReversalCashParams{
		MerchantID: mid, PaymentID: original, ReversalID: reversal.ID, PaidAmount: paid,
	})
	if err != nil {
		return err
	}
	after := before + min(-reversal.Amount, paid-before)
	units := func(cash int64) int64 {
		return new(big.Int).Quo(new(big.Int).Mul(big.NewInt(grant.Units), big.NewInt(cash)), big.NewInt(paid)).Int64()
	}
	now := s.now()
	book := balance.New(q, mid, func() time.Time { return now })
	coord := balance.Coord{Operation: balance.OpCreditAdjustment, Source: "credit", SourceID: reversal.ID.String()}
	_, err = book.AdjustDown(ctx, grant.CustomerID, grant.Unit, units(after)-units(before), grant.ID, coord, &reversal.ID)
	return err
}
