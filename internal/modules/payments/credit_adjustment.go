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
	"github.com/open-rails/openrails/internal/modules/ledger"
)

// adjustPurchasedUnits is the credit effect of a settled payment debit, in
// the transaction that settled it (syncReversals runs once per reversal):
// its share of the units the payment bought, withdrawn from the grant it
// bought as far as that grant still holds them, the refund row naming the
// reversal. A payment that bought no grant withdraws nothing. The refund
// already holds the customer's lock.
func (s *PaymentService) adjustPurchasedUnits(ctx context.Context, mid, original, reversalID uuid.UUID) error {
	q := s.db.Gen(ctx)
	reversal, err := q.GetPaymentByID(ctx, gen.GetPaymentByIDParams{MerchantID: mid, ID: reversalID})
	if err != nil || reversal.Status == nil || *reversal.Status != "succeeded" || reversal.Amount >= 0 || reversal.DeletedAt != nil {
		return err
	}
	grant, err := q.GetPurchasedWalletGrant(ctx, gen.GetPurchasedWalletGrantParams{MerchantID: mid, PaymentID: original})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if grant.PaidAmount <= 0 || grant.PaidCurrency == nil ||
		reversal.CustomerID != grant.CustomerID || reversal.Currency != *grant.PaidCurrency ||
		reversal.RefundedPaymentID == nil || *reversal.RefundedPaymentID != original || reversal.Amount == math.MinInt64 {
		return fmt.Errorf("settled reversal contradicts credit funding")
	}
	paid := grant.PaidAmount
	before, err := q.PreviousCreditReversalCash(ctx, gen.PreviousCreditReversalCashParams{
		MerchantID: mid, PaymentID: original, ReversalID: reversal.ID, PaidAmount: paid,
	})
	if err != nil {
		return err
	}
	after := before + min(-reversal.Amount, paid-before)
	units := func(cash int64) int64 {
		return new(big.Int).Quo(new(big.Int).Mul(big.NewInt(grant.Amount), big.NewInt(cash)), big.NewInt(paid)).Int64()
	}
	now := s.now()
	book := ledger.NewBook(q, mid, func() time.Time { return now })
	return book.RefundGrant(ctx, grant.ID, units(after)-units(before), creditAdjustment(reversal.ID), &reversal.ID)
}

// creditAdjustment is the balance log key of the units a reversal withdrew.
func creditAdjustment(reversal uuid.UUID) ledger.Coord {
	return ledger.Coord{Operation: ledger.OpCreditAdjustment, Source: "credit", SourceID: reversal.String()}
}

// UnitsWithdrawn reports whether a reversal withdrew units of the credit
// grant its charge bought: its withdrawal from that grant, the only one it
// draws (adjustPurchasedUnits).
func (s *PaymentService) UnitsWithdrawn(ctx context.Context, mid, original, reversal uuid.UUID) (bool, error) {
	q := s.db.Gen(ctx)
	grant, err := q.GetPurchasedWalletGrant(ctx, gen.GetPurchasedWalletGrantParams{MerchantID: mid, PaymentID: original})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	key := creditAdjustment(reversal)
	_, err = q.GetWalletTransactionAtKey(ctx, gen.GetWalletTransactionAtKeyParams{MerchantID: mid, CustomerID: grant.CustomerID, Currency: grant.Currency,
		Operation: string(key.Operation), Source: key.Source, SourceID: key.SourceID, Type: string(ledger.Refund), GrantID: grant.ID})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}
