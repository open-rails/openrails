package ledger

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/modules/invoices/usage"
	"github.com/open-rails/openrails/internal/shared/moneyutil"
	"github.com/open-rails/openrails/internal/shared/uuidutil"
)

// priceDropSource is the line of a price drop moved off the draft.
const priceDropSource = "price_drop"

// creditBack gives back, in a real currency, what a posting's fall took beyond
// what the current draft could absorb: the draft keeps a price_drop line moving
// it out, and it comes off the customer's unpaid issued usage invoices first
// (newest first), then refunds cash-settled usage payments on their payment
// rail (cash is refunded as cash, never silently turned into credits), and
// finally restores up to the customer's net credit-paid usage balance as a
// closed-loop billing credit grant (usage_reversal). Beyond those, a staff
// incident is raised.
func (s *Service) creditBack(ctx context.Context, q *gen.Queries, a *usageAccount, coord Coord, amount int64) error {
	if err := q.AddUsagePriceDropLine(ctx, gen.AddUsagePriceDropLineParams{MerchantID: a.merchant, ID: uuidutil.NewV7(), InvoiceID: a.draft.ID, CustomerID: a.customer,
		Description: "price drop credited to earlier invoices", Source: priceDropSource, Amount: amount, Now: a.now}); err != nil {
		return err
	}
	left := amount
	issued, err := q.ListIssuedUsageInvoicesDue(ctx, gen.ListIssuedUsageInvoicesDueParams{MerchantID: a.merchant, CustomerID: a.customer, Currency: a.currency})
	if err != nil {
		return err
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
			return err
		}
		left -= off
	}
	if left == 0 {
		return nil
	}
	source, err := uuid.Parse(coord.SourceID)
	if err != nil {
		return err
	}
	paid, err := q.ListCustomerCashSettlements(ctx, gen.ListCustomerCashSettlementsParams{MerchantID: a.merchant, CustomerID: a.customer, Currency: a.currency})
	if err != nil {
		return err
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
			return errors.New("ledger: no overpayment refunder is installed")
		}
		if err := RefundOverpaid(ctx, s.db.InTx(q), p.ID, source, refund, s.clock); err != nil {
			return err
		}
		left -= refund
	}
	if left == 0 {
		return nil
	}
	creditSpent, err := q.SumCustomerUsageCreditSpent(ctx, gen.SumCustomerUsageCreditSpentParams{
		MerchantID: a.merchant, CustomerID: a.customer, Currency: a.currency,
	})
	if err != nil {
		return err
	}
	if give := min(left, creditSpent); give > 0 {
		if err := s.creditFall(ctx, q, a, coord, give); err != nil {
			return err
		}
		left -= give
	}
	if left == 0 {
		return nil
	}
	raw, err := json.Marshal(map[string]any{"customer_id": a.customer.String(), "currency": a.currency, "invoice_id": a.draft.ID.String(),
		"posting": coord.SourceID, "amount": string(moneyutil.FormatWire(left, a.currency))})
	if err != nil {
		return err
	}
	_, err = incidents.Raise(ctx, q, incidents.Incident{Merchant: a.merchant, Type: incidents.ChargeUnexpected, Subject: incidents.ChargeOverpaid, Severity: incidents.High,
		Action:   "A usage price drop gave back amount that no invoice was due and no payment or billing credit can return: credit the customer, and dismiss the item saying how.",
		Evidence: raw}, incidents.Item{Key: coord.SourceID, Body: raw})
	return err
}
