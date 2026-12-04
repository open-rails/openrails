package money

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/money/balance"
)

// overpay keeps what a payment paid beyond what a usage invoice had due as
// the customer's credit: an overpayment grant in the payment's currency,
// paid at face and naming the payment, once per payment. What a customer
// owes never goes below zero; money that cannot be held as a grant (a
// merchant's unit, which is never paid in) is never overpaid here.
func overpay(ctx context.Context, q *gen.Queries, merchantID, customer uuid.UUID, currency string, excess int64, payment uuid.UUID, now time.Time) error {
	if excess <= 0 {
		return nil
	}
	book := balance.New(q, merchantID, func() time.Time { return now })
	_, err := book.Issue(ctx, balance.Issue{Customer: customer, Currency: currency, Amount: excess, Funding: balance.Overpayment,
		PaidAmount: excess, PaidCurrency: &currency, Source: "overpayment", SourceID: payment.String(), Invoker: customer.String(), Payment: &payment})
	return err
}
