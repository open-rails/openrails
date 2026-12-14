package ledger

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
)

// checkoutCreditDraw is where older checkouts drew credit at open.
func checkoutCreditDraw(id uuid.UUID) Draw {
	return Draw{Coord: Coord{Operation: OpInvoice, Source: "checkout_credit", SourceID: "checkout:" + id.String()}}
}

// CheckoutAttemptDraw is where a checkout payment attempt draws credit.
func CheckoutAttemptDraw(attempt uuid.UUID) Draw {
	return Draw{Coord: Coord{Operation: OpInvoice, Source: "checkout_credit", SourceID: "attempt:" + attempt.String()}}
}

// ReturnCheckoutCredit gives back the allocation of an admitted checkout
// attempt, or its outstanding draw from before draws moved to admission.
// A nil attempt returns only a draw made at open. The caller locks the
// customer and checkout before selecting the attempt to return.
func (b *Book) ReturnCheckoutCredit(ctx context.Context, row gen.BillingCheckoutSession, attempt uuid.UUID) error {
	if row.CreditedAmount == 0 {
		return nil
	}
	customer, currency := *row.CustomerID, *row.Currency
	held, err := b.q.CheckoutCreditStillHeld(ctx, gen.CheckoutCreditStillHeldParams{
		MerchantID: b.merchant, CustomerID: customer, Currency: currency, ID: row.ID,
	})
	if err != nil {
		return err
	}
	if held {
		return b.GiveBackDrawn(ctx, customer, currency, checkoutCreditDraw(row.ID), row.CreditedAmount, row.CreditedAmount,
			Coord{Operation: OpCreditRelease, Source: "checkout_expire", SourceID: "checkout_expire:" + row.ID.String()}, nil)
	}
	if attempt == uuid.Nil {
		return nil
	}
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
