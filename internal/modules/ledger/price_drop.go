package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/modules/invoices/usage"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// priceDropSource is the line of a price drop moved off the draft.
const priceDropSource = "price_drop"

// creditBack gives back, in a real currency, what a posting's fall took
// beyond what the draft had due: off the customer's issued invoices still
// due, newest first, as a dated line on each; then as credit, up to what its
// usage drew of grants since the earliest fallen period began (creditFall);
// then refunded on the payments that paid its usage, through their rail (an
// item for staff where none can). Credit is never refunded as cash: a refund
// returns only what no credit paid. Beyond those, a staff incident. It
// answers what it moved off the draft, which keeps a line moving it out: all
// of it but the credit the draft was itself paid with.
func (s *Service) creditBack(ctx context.Context, q *gen.Queries, a *usageAccount, coord Coord, amount int64, since time.Time) (int64, error) {
	left := amount
	issued, err := q.ListIssuedUsageInvoicesDue(ctx, gen.ListIssuedUsageInvoicesDueParams{MerchantID: a.merchant, CustomerID: a.customer, Currency: a.currency})
	if err != nil {
		return 0, err
	}
	for _, invoice := range issued {
		if left == 0 {
			break
		}
		if invoice.ID == a.draft.ID {
			continue
		}
		off := min(usage.Due(invoice), left)
		if off <= 0 {
			continue
		}
		if _, err := usage.WriteDownIssued(ctx, s.db.InTx(q), invoice, off, priceDropSource, "price drop", a.now); err != nil {
			return 0, err
		}
		left -= off
	}
	var credited int64
	if left > 0 {
		if credited, err = s.creditFall(ctx, q, a, coord, left, since, false); err != nil {
			return 0, err
		}
		left -= credited
	}
	if left > 0 {
		source, err := uuid.Parse(coord.SourceID)
		if err != nil {
			return 0, err
		}
		paid, err := q.ListCustomerCashSettlements(ctx, gen.ListCustomerCashSettlementsParams{MerchantID: a.merchant, CustomerID: a.customer, Currency: a.currency})
		if err != nil {
			return 0, err
		}
		for _, p := range paid {
			if left == 0 {
				break
			}
			refund := min(max(p.Settled-p.Returned-p.Reversed, 0), left)
			if refund <= 0 {
				continue
			}
			if RefundOverpaid == nil {
				return 0, errors.New("ledger: no overpayment refunder is installed")
			}
			if err := RefundOverpaid(ctx, s.db.InTx(q), p.ID, source, refund, s.clock); err != nil {
				return 0, err
			}
			left -= refund
		}
	}
	if left > 0 {
		raw, err := json.Marshal(map[string]any{"customer_id": a.customer.String(), "currency": a.currency, "invoice_id": a.draft.ID.String(),
			"posting": coord.SourceID, "amount": strconv.FormatInt(left, 10)})
		if err != nil {
			return 0, err
		}
		if _, err := incidents.Raise(ctx, q, incidents.Incident{Merchant: a.merchant, Type: incidents.ChargeUnexpected, Subject: incidents.ChargeOverpaid, Severity: incidents.High,
			Action:   "A usage price drop gave back amount that no invoice was due and no payment or credit can return: credit the customer, and dismiss the item saying how.",
			Evidence: raw}, incidents.Item{Key: coord.SourceID, Body: raw}); err != nil {
			return 0, err
		}
	}
	var draftPaid int64
	if a.draft.AmountPaid != nil {
		draftPaid = *a.draft.AmountPaid
	}
	moved := amount - min(credited, draftPaid)
	if moved > 0 {
		if err := q.AddUsagePriceDropLine(ctx, gen.AddUsagePriceDropLineParams{MerchantID: a.merchant, ID: uuidutil.NewV7(), InvoiceID: a.draft.ID, CustomerID: a.customer,
			Description: "price drop credited to earlier invoices", Source: priceDropSource, Amount: moved, Now: a.now}); err != nil {
			return 0, err
		}
	}
	return moved, nil
}
