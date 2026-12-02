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
	"github.com/open-rails/openrails/internal/modules/money/books"
	"github.com/open-rails/openrails/internal/modules/money/credits"
	"github.com/open-rails/openrails/internal/modules/money/ledger"
)

// adjustPurchasedUnits is the credit effect of a settled payment debit.
// The refund already holds the customer's lock. The receipt covers zero
// and is written with the units and the ordinary cash reversal.
func (s *PaymentService) adjustPurchasedUnits(ctx context.Context, mid, original, reversalID uuid.UUID) error {
	q := s.db.Gen(ctx)
	reversal, err := q.GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: mid, ID: reversalID})
	if err != nil || reversal.CreditAdjustmentUnits != nil || reversal.Status != "succeeded" || reversal.Amount >= 0 || reversal.DeletedAt != nil {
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
	lots := credits.New(q, mid, func() time.Time { return now })
	coord := ledger.Coord{Operation: ledger.OpCreditAdjustment, Source: "credit", SourceID: reversal.ID.String()}
	legs, err := lots.AdjustDown(ctx, grant.CustomerID, grant.Unit, units(after)-units(before), grant.ID, coord)
	if err != nil {
		return err
	}
	// A usage invoice can leave purchased change. Its ordinary cash path
	// accounts for the repayment and any change without a credit line.
	payment, err := q.GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: mid, ID: original})
	if err != nil {
		return err
	}
	gl := books.New(q, mid)
	var debited int64
	for _, leg := range legs {
		debited += leg.Amount
		if *leg.CreditGrantID == grant.ID && payment.LedgerTransferID == nil {
			continue // The cash posting releases this purchase's deferred value.
		}
		lot, err := lots.Get(ctx, *leg.CreditGrantID)
		if err != nil {
			return err
		}
		if err := gl.MoveCredit(ctx, books.CreditLotOf(lot), books.CreditMove{
			Kind: books.CreditAdjusted, Units: leg.Amount, At: now, Coord: coord,
		}); err != nil {
			return err
		}
	}
	_, err = q.RecordCreditAdjustment(ctx, gen.RecordCreditAdjustmentParams{MerchantID: mid, ReversalID: reversal.ID, Units: debited})
	return err
}
