// Package owed settles a customer's debt: from newly funded credit, and
// again from a usage invoice payment's won dispute.
package owed

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/open-rails/openrails/internal/db"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/invoices/usage"
	"github.com/open-rails/openrails/internal/modules/money/balance"
)

// Repay applies min(owed, funded) of a just-funded wallet grant to what the
// customer owes, in the caller's transaction and under its customer lock:
// one owed_repayment on the grant per invoice it pays, at the funding's key, so
// the grant's own once-only deposit makes the repayment once-only too. It
// returns the amount repaid.
func Repay(ctx context.Context, d *db.DB, merchantID uuid.UUID, grant gen.BillingWalletGrant, funded int64, now time.Time) (int64, error) {
	q := d.Gen(ctx)
	currency, customer := grant.Unit, grant.CustomerID
	book := balance.New(q, merchantID, func() time.Time { return now })
	// The key the grant's deposit posts at.
	coord := balance.Coord{Operation: balance.OpDeposit, Source: "grant", SourceID: grant.ID.String()}
	return settle(ctx, d, merchantID, customer, currency, funded, nil, now, func(amount int64, invoice *uuid.UUID) error {
		legCoord := coord
		if invoice != nil {
			legCoord.SourceID = grant.ID.String() + ":" + invoice.String()
		}
		_, err := book.Repay(ctx, customer, currency, amount, legCoord, grant.ID, invoice)
		return err
	})
}

// settle applies up to amount to what the customer owes: first to the usage
// invoices that claim the debt, oldest first, then to debt no invoice claims
// yet. An invoice whose collection is in flight keeps its claim and its
// amount. leg posts each part, naming the invoice it pays (nil for debt no
// invoice claims); payment is what paid a completed invoice. It returns the
// amount applied.
func settle(ctx context.Context, d *db.DB, merchantID, customer uuid.UUID, currency string, amount int64, payment *uuid.UUID, now time.Time,
	leg func(amount int64, invoice *uuid.UUID) error) (int64, error) {
	if amount <= 0 {
		return 0, nil
	}
	q := d.Gen(ctx)
	owed, err := balance.New(q, merchantID, func() time.Time { return now }).Owed(ctx, customer, currency)
	if err != nil || owed <= 0 {
		return 0, err
	}
	claims, err := q.ListOwedInvoiceClaims(ctx, gen.ListOwedInvoiceClaimsParams{MerchantID: merchantID, CustomerID: customer, Currency: currency})
	if err != nil {
		return 0, err
	}
	var billed, inFlight int64
	for _, c := range claims {
		billed += c.AmountDue
		if c.PaymentStatus == "processing" {
			inFlight += c.AmountDue
		}
	}
	remaining := min(amount, owed-inFlight)
	if remaining <= 0 {
		return 0, nil
	}
	applied := int64(0)
	for _, c := range claims {
		if remaining == 0 {
			break
		}
		if c.PaymentStatus == "processing" {
			continue
		}
		part := min(remaining, c.AmountDue)
		invoice := c.ID
		if err := leg(part, &invoice); err != nil {
			return 0, err
		}
		if _, err := usage.Pay(ctx, d, merchantID, invoice, part, payment, nil, now); err != nil {
			return 0, fmt.Errorf("owed settlement: invoice %s: %w", invoice, err)
		}
		remaining -= part
		applied += part
	}
	if part := min(remaining, max(owed-billed, 0)); part > 0 {
		if err := leg(part, nil); err != nil {
			return 0, err
		}
		applied += part
	}
	return applied, nil
}
