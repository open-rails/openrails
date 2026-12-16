package ledger

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/db/models"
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
	attempt, err := b.checkoutDrawAttempt(ctx, row, attempt)
	if err != nil {
		return err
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

func (b *Book) checkoutDrawAttempt(ctx context.Context, row gen.BillingCheckoutSession, attempt uuid.UUID) (uuid.UUID, error) {
	if row.CollectionActionID != nil && *row.CollectionActionID == attempt {
		return b.q.GetCheckoutActionDrawRoot(ctx, gen.GetCheckoutActionDrawRootParams{
			MerchantID: b.merchant, CheckoutSessionID: row.ID, ActionID: attempt,
		})
	}
	if row.CollectionID != nil && *row.CollectionID == attempt {
		collection, err := b.q.GetCollection(ctx, gen.GetCollectionParams{MerchantID: b.merchant, ID: attempt})
		if err != nil {
			return uuid.Nil, err
		}
		var state struct {
			DrawAttempt uuid.UUID `json:"credit_draw_attempt"`
		}
		if len(collection.RailState) > 0 {
			if err := json.Unmarshal(collection.RailState, &state); err != nil {
				return uuid.Nil, err
			}
			if state.DrawAttempt != uuid.Nil {
				attempt = state.DrawAttempt
			}
		}
	}
	return attempt, nil
}

// ReturnInvoicePrepaidCredit gives back the credit drawn for a paid checkout
// or renewal. The caller holds the customer's lock and validates the invoice.
func (b *Book) ReturnInvoicePrepaidCredit(ctx context.Context, invoice gen.BillingInvoice) error {
	draw := Draw{Coord: Coord{Operation: OpInvoice, Source: "renewal_credit"}, Invoice: invoice.ID}
	// Renewal invoices also name the checkout that started the subscription.
	if invoice.Origin == string(billing.InvoiceOriginCheckout) {
		row, err := b.q.GetCheckoutSession(ctx, gen.GetCheckoutSessionParams{MerchantID: b.merchant, ID: *invoice.CheckoutSessionID})
		if err != nil {
			return err
		}
		attempt := models.DerefUUID(row.CollectionActionID)
		if row.CollectionID != nil {
			attempt = *row.CollectionID
		}
		attempt, err = b.checkoutDrawAttempt(ctx, row, attempt)
		if err != nil {
			return err
		}
		draw = CheckoutAttemptDraw(attempt)
	}
	coord := Coord{Operation: OpCreditRelease, Source: "prepaid_credit_return", SourceID: "prepaid_credit_return:" + invoice.ID.String()}
	return b.GiveBackDrawn(ctx, invoice.CustomerID, invoice.Currency, draw, invoice.CreditedAmount, invoice.CreditedAmount, coord, &invoice.ID)
}
