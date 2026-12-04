// Package receivable settles what a customer owes, its usage invoices' due:
// from newly funded credit, and again from a usage invoice payment's won
// dispute. Every amount it moves goes through the usage invoice writes,
// which move the receivable with them.
package receivable

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	unit "github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/invoices/usage"
	"github.com/open-rails/openrails/internal/modules/money/balance"
)

// Repay applies up to funded of a just-funded grant to what the customer
// owes, in the caller's transaction and under its customer lock: one spend
// from the grant per usage invoice it pays, naming the invoice, at the
// funding's key (grant id and invoice), so a replay spends and pays nothing
// again. It returns the amount repaid.
func Repay(ctx context.Context, d *db.DB, merchantID uuid.UUID, grant gen.BillingWalletGrant, funded int64, now time.Time) (int64, error) {
	if unit.IsUnitCode(grant.Currency) {
		return 0, nil
	}
	book := balance.New(d.Gen(ctx), merchantID, func() time.Time { return now })
	return settle(ctx, d, merchantID, grant.CustomerID, grant.Currency, min(funded, grant.Remaining), nil, now, func(amount int64, invoice uuid.UUID) (bool, error) {
		coord := balance.Coord{Operation: balance.OpDeposit, Source: "grant", SourceID: grant.ID.String() + ":" + invoice.String()}
		return book.PayDue(ctx, grant.CustomerID, grant.Currency, amount, coord, grant.ID, invoice)
	})
}

// settle applies up to amount to the usage invoices that claim what the
// customer owes, oldest first; one whose collection is in flight keeps its
// claim and its amount. leg records each part (a spend naming the invoice;
// nil for cash a payment brought) and reports whether it applied; only an
// applied part pays its invoice. payment is what paid a completed invoice.
// It returns the amount applied.
func settle(ctx context.Context, d *db.DB, merchantID, customer uuid.UUID, currency string, amount int64, payment *uuid.UUID, now time.Time,
	leg func(amount int64, invoice uuid.UUID) (bool, error)) (int64, error) {
	if amount <= 0 {
		return 0, nil
	}
	q := d.Gen(ctx)
	claims, err := q.ListOwedInvoiceClaims(ctx, gen.ListOwedInvoiceClaimsParams{MerchantID: merchantID, CustomerID: customer, Currency: currency})
	if err != nil {
		return 0, err
	}
	applied := int64(0)
	for _, c := range claims {
		if applied == amount {
			break
		}
		if c.PaymentStatus == "processing" {
			continue
		}
		part := min(amount-applied, c.AmountDue)
		if leg != nil {
			ok, err := leg(part, c.ID)
			if err != nil {
				return applied, err
			}
			if !ok {
				// A replayed leg paid its invoice when it first applied.
				applied += part
				continue
			}
		}
		if _, err := usage.Pay(ctx, d, merchantID, c.ID, part, payment, nil, now); err != nil {
			return applied, fmt.Errorf("receivable: settle invoice %s: %w", c.ID, err)
		}
		applied += part
	}
	return applied, nil
}
