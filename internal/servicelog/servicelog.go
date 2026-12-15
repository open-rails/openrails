// Package servicelog records the service a paid invoice line sells, which
// revenue is recognised over on read: fulfilment sets it once, and the end
// hooks of subscriptions and access windows move an early end, only ever
// earlier, so a closed month never changes.
package servicelog

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	unit "github.com/open-rails/openrails/internal/currency"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/modules/ledger"
	"github.com/open-rails/openrails/internal/shared/calendarutil"
)

// Record sets, once, the service each paid line of a completed invoice
// sells: a subscription's period (by the month for a calendar price), a
// purchase's access window, or delivery at once at the payment. A timed line
// whose access is not granted yet waits for the caller that grants it to
// record the invoice again. services names the service of a line its caller
// knows better than the invoice does. A usage invoice, a line that buys
// credit and a provider's tax or shipping line sell no service.
func Record(ctx context.Context, q *gen.Queries, merchant, invoiceID uuid.UUID, services map[uuid.UUID]ledger.ServicePeriod) error {
	invoice, err := q.GetInvoice(ctx, gen.GetInvoiceParams{MerchantID: merchant, ID: invoiceID})
	if err != nil {
		return err
	}
	if invoice.Status != "paid" || invoice.CompletedAt == nil || invoice.Origin == "usage" || invoice.Total <= 0 {
		return nil
	}
	if _, ok := unit.Lookup(invoice.Currency); !ok && !unit.IsUnitCode(invoice.Currency) {
		return nil
	}
	lines, err := q.ListInvoiceLines(ctx, gen.ListInvoiceLinesParams{MerchantID: merchant, InvoiceIds: []uuid.UUID{invoiceID}})
	if err != nil {
		return err
	}
	at, err := paidAt(ctx, q, invoice)
	if err != nil {
		return err
	}
	for _, line := range lines {
		if line.ServiceStartsAt != nil || line.Amount-line.DiscountAmount <= 0 || line.Source != nil && *line.Source == "provider_adjustment" {
			continue
		}
		credit, err := creditLine(ctx, q, line)
		if err != nil {
			return err
		}
		if credit {
			continue
		}
		svc, ended, access, ready, err := plan(ctx, q, invoice, line, services, at)
		if err != nil {
			return fmt.Errorf("servicelog: invoice line %s: %w", line.ID, err)
		}
		if !ready {
			continue
		}
		if _, err := q.SetInvoiceLineService(ctx, gen.SetInvoiceLineServiceParams{MerchantID: merchant, ID: line.ID, StartsAt: svc.Starts, EndsAt: svc.Ends, EndedAt: ended, ProductAccessID: access}); err != nil {
			return err
		}
	}
	return nil
}

// paidAt is when a bill was paid: when the last money it took arrived, or
// when it completed if earlier.
func paidAt(ctx context.Context, q *gen.Queries, invoice gen.BillingInvoice) (time.Time, error) {
	at := *invoice.CompletedAt
	receipts, err := q.ListInvoiceReceipts(ctx, gen.ListInvoiceReceiptsParams{MerchantID: invoice.MerchantID, InvoiceID: invoice.ID})
	if err != nil {
		return at, err
	}
	var last time.Time
	for _, p := range receipts {
		if p.OccurredAt.After(last) && !p.OccurredAt.After(at) {
			last = p.OccurredAt
		}
	}
	if !last.IsZero() {
		at = last
	}
	return at.UTC().Truncate(time.Microsecond), nil
}

// plan is the service a paid line sells, an end already reached (a
// subscription's, revoked access) and the access window that serves it;
// ready is false for timed access not yet granted.
func plan(ctx context.Context, q *gen.Queries, invoice gen.BillingInvoice, line gen.BillingInvoiceLine, services map[uuid.UUID]ledger.ServicePeriod, at time.Time) (svc ledger.ServicePeriod, ended *time.Time, access *uuid.UUID, ready bool, err error) {
	switch {
	case line.BillingIntervalHours != nil || line.BillingIntervalMonths != nil || invoice.PeriodStartsAt != nil:
		months := 0
		if line.BillingIntervalMonths != nil {
			months = int(*line.BillingIntervalMonths)
		}
		switch known, ok := services[line.ID]; {
		case ok:
			svc = known
		case invoice.PeriodStartsAt != nil && invoice.PeriodEndsAt != nil:
			svc = ledger.ServicePeriod{Starts: *invoice.PeriodStartsAt, Ends: *invoice.PeriodEndsAt, Months: months}
		case months > 0:
			svc = ledger.ServicePeriod{Starts: *invoice.CompletedAt, Ends: calendarutil.AddMonths(*invoice.CompletedAt, months), Months: months}
		case line.BillingIntervalHours != nil:
			svc = ledger.ServicePeriod{Starts: *invoice.CompletedAt, Ends: invoice.CompletedAt.Add(time.Duration(*line.BillingIntervalHours) * time.Hour)}
		}
		// An end before the line was paid (a charge after cancellation, a
		// subscription imported canceled) is its early end; a replaced
		// subscription (an upgrade) keeps its periods running.
		subscription := line.SubscriptionID
		if subscription == nil {
			subscription = invoice.SubscriptionID
		}
		if subscription != nil {
			sub, err := q.GetSubscriptionByID(ctx, gen.GetSubscriptionByIDParams{MerchantID: invoice.MerchantID, ID: *subscription})
			switch {
			case err == nil && sub.EndedAt != nil && (sub.EndReason == nil || *sub.EndReason != "upgrade"):
				// A still-billing ended subscription with unknown end_reason whose
				// historical ended_at predates this renewal's service start is
				// still serving the billed cycle; keep full period deferral.
				if !(sub.EndReason != nil && *sub.EndReason == "unknown" && sub.EndedAt.Before(svc.Starts)) {
					ended = sub.EndedAt
				}
			case err != nil && !errors.Is(err, pgx.ErrNoRows):
				return svc, nil, nil, false, err
			}
		}
	case line.AccessDurationHours != nil:
		var window gen.BillingProductAccess
		switch {
		case line.ProductAccessID != nil:
			window, err = q.GetProductAccessByID(ctx, gen.GetProductAccessByIDParams{MerchantID: invoice.MerchantID, ID: *line.ProductAccessID})
		case invoice.PaymentID != nil && line.ProductID != nil:
			window, err = q.GetPurchaseAccessByPayment(ctx, gen.GetPurchaseAccessByPaymentParams{MerchantID: invoice.MerchantID, PaymentID: *invoice.PaymentID, ProductID: *line.ProductID})
		default:
			return svc, nil, nil, false, nil
		}
		if errors.Is(err, pgx.ErrNoRows) || err == nil && window.EndsAt == nil {
			return svc, nil, nil, false, nil
		}
		if err != nil {
			return svc, nil, nil, false, err
		}
		svc, ended, access = ledger.ServicePeriod{Starts: window.StartsAt, Ends: *window.EndsAt}, window.RevokedAt, &window.ID
	default:
		if known, ok := services[line.ID]; ok {
			svc = known
		} else {
			svc = ledger.ServicePeriod{Starts: at, Ends: at}
		}
	}
	if svc.Ends.Before(svc.Starts) || svc.Ends.Equal(svc.Starts) && (line.BillingIntervalHours != nil || line.BillingIntervalMonths != nil || line.AccessDurationHours != nil) {
		return svc, nil, nil, false, fmt.Errorf("no service period to recognise over")
	}
	return svc.Calendar(), ended, access, true, nil
}

// creditLine reports a line that buys credit: its money is its wallet grant's.
func creditLine(ctx context.Context, q *gen.Queries, line gen.BillingInvoiceLine) (bool, error) {
	if granted(line.CreditGrant) {
		return true, nil
	}
	if line.ProductID == nil {
		return false, nil
	}
	product, err := q.GetProductByID(ctx, gen.GetProductByIDParams{MerchantID: line.MerchantID, ID: *line.ProductID})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil && granted(product.CreditGrant), err
}

func granted(raw []byte) bool { return len(raw) > 0 && string(raw) != "null" }

// CreditLine reports a line that buys credit, for revenue's reads.
func CreditLine(ctx context.Context, q *gen.Queries, line gen.BillingInvoiceLine) (bool, error) {
	return creditLine(ctx, q, line)
}

// EndSubscription ends, at a subscription's end, the service of its lines
// still serving then. A subscription replaced by an upgrade keeps its lines
// running.
func EndSubscription(ctx context.Context, q *gen.Queries, s gen.BillingSubscription) error {
	if s.EndedAt == nil || s.EndReason != nil && *s.EndReason == "upgrade" {
		return nil
	}
	if err := q.EndSubscriptionLines(ctx, gen.EndSubscriptionLinesParams{MerchantID: s.MerchantID, SubscriptionID: s.ID, EndedAt: *s.EndedAt}); err != nil {
		return fmt.Errorf("servicelog: end subscription %s's lines: %w", s.ID, err)
	}
	if err := q.EndInvoiceSubscriptionLines(ctx, gen.EndInvoiceSubscriptionLinesParams{MerchantID: s.MerchantID, SubscriptionID: s.ID, EndedAt: *s.EndedAt}); err != nil {
		return fmt.Errorf("servicelog: end subscription %s's invoices' lines: %w", s.ID, err)
	}
	return nil
}

// EndSubscriptionProductLines ends, at endedAt, the service of one product's
// lines on a subscription (e.g. an immediate add-on removal with access
// revoked). Only ever moves service_ended_at earlier.
func EndSubscriptionProductLines(ctx context.Context, q *gen.Queries, merchant, subscriptionID, productID uuid.UUID, endedAt time.Time) error {
	if err := q.EndSubscriptionProductLines(ctx, gen.EndSubscriptionProductLinesParams{
		MerchantID: merchant, SubscriptionID: subscriptionID, ProductID: productID, EndedAt: endedAt.UTC(),
	}); err != nil {
		return fmt.Errorf("servicelog: end subscription %s product %s lines: %w", subscriptionID, productID, err)
	}
	return nil
}

// EndPaymentLines ends, at endedAt, the service of paid invoice lines funded
// by a refunded payment whose access was revoked.
func EndPaymentLines(ctx context.Context, q *gen.Queries, merchant, paymentID uuid.UUID, endedAt time.Time) error {
	if err := q.EndPaymentInvoiceLines(ctx, gen.EndPaymentInvoiceLinesParams{
		MerchantID: merchant, PaymentID: paymentID, EndedAt: endedAt.UTC(),
	}); err != nil {
		return fmt.Errorf("servicelog: end payment %s lines: %w", paymentID, err)
	}
	return nil
}

// EndAccess ends each access window's lines at the first of its revocation,
// deletion and end.
func EndAccess(ctx context.Context, q *gen.Queries, merchant uuid.UUID, access []uuid.UUID) error {
	if len(access) == 0 {
		return nil
	}
	rows, err := q.ListProductAccessEnds(ctx, gen.ListProductAccessEndsParams{MerchantID: merchant, Ids: access})
	if err != nil {
		return fmt.Errorf("servicelog: read access ends: %w", err)
	}
	for _, a := range rows {
		var ended *time.Time
		for _, t := range []*time.Time{a.RevokedAt, a.DeletedAt, a.EndsAt} {
			if t != nil && (ended == nil || t.Before(*ended)) {
				ended = t
			}
		}
		if ended == nil {
			continue
		}
		if err := q.EndAccessLines(ctx, gen.EndAccessLinesParams{MerchantID: merchant, ProductAccessID: a.ID, EndedAt: *ended}); err != nil {
			return fmt.Errorf("servicelog: end access %s's lines: %w", a.ID, err)
		}
	}
	return nil
}
