package ledger

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
)

// CheckoutAttemptDraw is where a checkout payment attempt draws credit.
func CheckoutAttemptDraw(attempt uuid.UUID) Draw {
	return Draw{Coord: Coord{Operation: OpInvoice, Source: "checkout_credit", SourceID: "attempt:" + attempt.String()}}
}

// ReturnCheckoutCredit gives back the allocation of an admitted checkout attempt.
// The caller locks the customer and checkout before selecting the attempt.
func (b *Book) ReturnCheckoutCredit(ctx context.Context, row gen.BillingCheckoutSession, attempt uuid.UUID) error {
	if row.CreditedAmount == 0 {
		return nil
	}
	customer, currency := *row.CustomerID, *row.Currency
	if row.CollectionID != nil && *row.CollectionID == attempt {
		collection, err := b.q.GetCollection(ctx, gen.GetCollectionParams{MerchantID: b.merchant, ID: attempt})
		if err != nil {
			return err
		}
		var state struct {
			DrawAttempt uuid.UUID `json:"credit_draw_attempt"`
		}
		if len(collection.RailState) > 0 {
			if err := json.Unmarshal(collection.RailState, &state); err != nil {
				return err
			}
			if state.DrawAttempt != uuid.Nil {
				attempt = state.DrawAttempt
			}
		}
	}
	draw := CheckoutAttemptDraw(attempt)
	rows, err := b.atKey(ctx, customer, currency, Spend, draw.Coord)
	if err != nil {
		return err
	}
	// The checkout can have been re-quoted since this attempt drew credit.
	var amount int64
	for _, spend := range rows {
		amount -= spend.Amount
	}
	return b.GiveBackDrawn(ctx, customer, currency, draw, amount, amount,
		Coord{Operation: OpCreditRelease, Source: "checkout_void", SourceID: "checkout_void:" + attempt.String()}, nil)
}
