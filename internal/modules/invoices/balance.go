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
	"github.com/open-rails/openrails/internal/modules/money/balance"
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
// rate. The customer's usage and running charges post first, lapsed grants
// expiring in turn, so grants are spent in time order.
func (s *Service) payFromBalance(ctx context.Context, d *db.DB, invoice *Invoice) (Outcome, error) {
	q := d.Gen(ctx)
	now := s.now()
	grants := balance.New(q, invoice.MerchantID, s.now)
	if _, err := grants.SettleRunningCharges(ctx, invoice.CustomerID, invoice.Currency, now); err != nil {
		return "", err
	}
	available, err := availableUnits(ctx, q, invoice, now)
	if err != nil {
		return "", err
	}
	if available < invoice.Total {
		return "", ErrBalanceShort
	}
	for _, line := range invoice.Lines {
		if line.Amount == 0 {
			continue
		}
		coord := balance.Coord{Operation: balance.OpInvoice, Source: "order_line", SourceID: line.ID.String()}
		into := &balance.Line{Invoice: invoice.ID, InvoiceLine: line.ID, Product: line.ProductID}
		if _, err := grants.SpendInto(ctx, invoice.CustomerID, invoice.Currency, line.Amount, invoice.CustomerID.String(), "order", coord, into); err != nil {
			if errors.Is(err, balance.ErrInsufficientCredits) {
				return "", ErrBalanceShort
			}
			return "", fmt.Errorf("pay invoice line %s from the balance: %w", line.ID, err)
		}
	}
	return s.settle(ctx, d, invoice, nil)
}

// availableUnits is the customer's balance in the invoice's unit less its
// pending usage and running charges' accrual.
func availableUnits(ctx context.Context, q *gen.Queries, invoice *Invoice, now time.Time) (int64, error) {
	row, found, err := balance.New(q, invoice.MerchantID, func() time.Time { return now }).Get(ctx, invoice.CustomerID, invoice.Currency)
	if err != nil || !found {
		return 0, err
	}
	unposted, err := balance.ReadUnposted(ctx, q, balance.Ledger(q), invoice.MerchantID, invoice.CustomerID, invoice.Currency, now, nil)
	if err != nil {
		return 0, err
	}
	return row.Balance - unposted.Pending - unposted.Accrued, nil
}
