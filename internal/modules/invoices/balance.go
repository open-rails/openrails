package invoices

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/shared/apperr"
)

// ErrBalanceShort refuses an invoice in a merchant's unit its customer's
// balance does not cover.
var ErrBalanceShort = apperr.New(http.StatusPaymentRequired, billing.CodeInsufficientCredits, "The customer's balance does not cover the invoice.")

// InMerchantUnit reports whether an invoice's currency is a merchant's own
// unit: its balance pays it, never a provider.
func InMerchantUnit(code string) bool { return currency.IsUnitCode(code) }

// payFromBalance pays a locked open invoice in a merchant's unit from its
// customer's balance in that unit, then settles it: each line draws the live
// grants, soonest expiry first, one spend per grant at (order, order_line, line),
// naming the invoice; the line's revenue is its grants' money at each grant's
// rate. The customer's credit allowances issue the window now falls in, and
// its usage and running charges post first, lapsed grants expiring in turn,
// so grants are spent in time order.
func (s *Service) payFromBalance(ctx context.Context, d *db.DB, invoice *Invoice) (Outcome, error) {
	q := d.Gen(ctx)
	now := s.now()
	grants := ledger.NewBook(q, invoice.MerchantID, s.now)
	if err := grants.IssueCredit(ctx, invoice.CustomerID, invoice.Currency, true); err != nil {
		return "", err
	}
	if _, err := grants.SettleRunningCharges(ctx, invoice.CustomerID, invoice.Currency, now); err != nil {
		return "", err
	}
	available, err := availableUnits(ctx, q, invoice, now)
	if err != nil {
		return "", err
	}
	if invoice.CreditedAmount > 0 {
		return "", fmt.Errorf("cannot pay credited invoice %s from the balance", invoice.ID)
	}
	if available < invoice.AmountDue() {
		return "", ErrBalanceShort
	}
	for _, line := range invoice.Lines {
		net := line.Amount - line.DiscountAmount
		if net <= 0 {
			continue
		}
		coord := ledger.Coord{Operation: ledger.OpInvoice, Source: "order_line", SourceID: line.ID.String()}
		into := &ledger.SpendLine{Invoice: invoice.ID, InvoiceLine: line.ID, Product: line.ProductID, Origin: billing.InvoiceOrigin(invoice.Origin)}
		if _, err := grants.SpendInto(ctx, invoice.CustomerID, invoice.Currency, net, invoice.CustomerID.String(), "order", coord, into); err != nil {
			if errors.Is(err, ledger.ErrInsufficientCredits) {
				return "", ErrBalanceShort
			}
			return "", fmt.Errorf("pay invoice line %s from the balance: %w", line.ID, err)
		}
	}
	return s.settle(ctx, d, invoice, nil)
}

// availableUnits is what the customer's wallet in the invoice's unit may
// spend now: its balance less its pending usage, running charges' accrual
// and what live gates hold of it.
func availableUnits(ctx context.Context, q *gen.Queries, invoice *Invoice, now time.Time) (int64, error) {
	return ledger.Available(ctx, q, invoice.MerchantID, invoice.CustomerID, invoice.Currency, now)
}
