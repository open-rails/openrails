package ledger

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jonboulle/clockwork"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/db/gen"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/invoices/usage"
	"github.com/open-rails/openrails/internal/modules/tax"
	"github.com/open-rails/openrails/internal/shared/timeutil"
)

// ConsolidateDraftInput describes a customer's draft usage invoice right before
// issuance at a billing period boundary.
type ConsolidateDraftInput struct {
	MerchantID     uuid.UUID
	CustomerID     uuid.UUID
	Currency       string
	InvoiceID      uuid.UUID
	PeriodStartsAt time.Time
	PeriodEndsAt   time.Time
	Now            time.Time
}

// ConsolidateDraftResult reports the net total face amount of consolidated
// subscription renewal lines and postpaid commit shortfall true-up lines
// attached onto the draft, together with their per-line scoped credit
// allocations and the tax of the renewal lines (part of AddedTotal).
type ConsolidateDraftResult struct {
	AddedTotal  int64
	Allocations []ScopedAllocation
	Tax         usage.Tax
}

// ConsolidatedTaxNeeded is a consolidated renewal whose external tax a usage
// close's transaction needs but was not calculated before it: the close
// rolls back, and closeTx calculates it outside and closes again.
type ConsolidatedTaxNeeded struct {
	SubscriptionID uuid.UUID
	At             time.Time
}

func (e *ConsolidatedTaxNeeded) Error() string {
	return fmt.Sprintf("consolidated renewal of subscription %s at %s needs its external tax calculated outside the transaction", e.SubscriptionID, e.At.Format(time.RFC3339Nano))
}

func (e *ConsolidatedTaxNeeded) Unwrap() error { return tax.ErrExternalRecalcNeeded }

// ConsolidatedTaxPrecomputer calculates, outside any transaction, the
// external tax of a subscription's renewal as a close at at prepares it.
type ConsolidatedTaxPrecomputer func(ctx context.Context, subscriptionID uuid.UUID, at time.Time) (*tax.Precomputed, error)

// SetConsolidatedTaxPrecomputer wires the external tax calculation of the
// renewals a usage close consolidates.
func (s *Service) SetConsolidatedTaxPrecomputer(fn ConsolidatedTaxPrecomputer) {
	s.precomputeConsolidatedTax = fn
}

// closeTx runs fn, which may close a usage period, in a merchant
// transaction. Each consolidated renewal whose external tax it needs is
// calculated outside it and fn runs again; a renewal that needs it again
// (its inputs changed meanwhile) fails the close, which its job retries.
func (s *Service) closeTx(ctx context.Context, fn func(context.Context, pgx.Tx) error) error {
	asked := map[ConsolidatedTaxNeeded]bool{}
	for {
		err := s.db.MerchantTx(ctx, fn)
		var need *ConsolidatedTaxNeeded
		if !errors.As(err, &need) || s.precomputeConsolidatedTax == nil || asked[*need] {
			return err
		}
		asked[*need] = true
		pre, perr := s.precomputeConsolidatedTax(ctx, need.SubscriptionID, need.At)
		if perr != nil {
			return perr
		}
		if pre == nil {
			return err
		}
		ctx = tax.WithPrecomputed(ctx, pre)
	}
}

// DraftConsolidator attaches aligned consolidated subscription renewal lines
// and due postpaid commit shortfall true-up lines onto a customer's draft
// usage invoice inside the issuance transaction.
type DraftConsolidator func(ctx context.Context, q *gen.Queries, in ConsolidateDraftInput) (ConsolidateDraftResult, error)

// SetDraftConsolidator wires the hook invoked right before usage.Issue
// finalizes a period usage invoice draft.
func (s *Service) SetDraftConsolidator(fn DraftConsolidator) {
	s.consolidateDraft = fn
}

// drawConsolidatedCredit draws scoped prepaid credit for consolidated
// subscription and commit true-up lines attached onto a usage draft right
// before issuance, respecting each line's DrawScope so usage-only credit never
// pays an attached subscription line.
func (s *Service) drawConsolidatedCredit(
	ctx context.Context,
	q *gen.Queries,
	a *usageAccount,
	invoiceID uuid.UUID,
	allocs []ScopedAllocation,
) (int64, error) {
	if len(allocs) == 0 {
		return 0, nil
	}
	book := *s
	book.clock = timeutil.FirstClock(clockwork.NewFakeClockAt(a.now))
	book.posting = &ledgerPosting{accruedAsOf: a.now, liveAt: a.now, invoice: invoiceID}
	key := MustIdempotencyKey(OpUsagePosting, usageInvoiceSourcePrefix+invoiceID.String(), "consolidate:"+invoiceID.String())
	drawPlan, _, _, err := book.spendBalanceThenOwedAllocationsTx(
		ctx, q, billing.CustomerID(a.customer), a.customer.String(), a.currency, key, allocs,
	)
	if err != nil {
		return 0, err
	}
	return drawPlan.Total, nil
}

// BillDueConsolidatedAccount wakes up a customer account in currency that has a
// due consolidated engine subscription (even with zero metered usage events in
// the period), opens the period's origin = 'usage' draft if needed, attaches
// due consolidated subscription + postpaid commit lines, and issues the
// consolidated hybrid invoice.
func (s *Service) BillDueConsolidatedAccount(ctx context.Context, customer uuid.UUID, currency string, now time.Time) (bool, error) {
	mid, err := merchant.Require(ctx)
	if err != nil {
		return false, err
	}
	billed := false
	err = s.closeTx(ctx, func(ctx context.Context, tx pgx.Tx) error {
		billed = false
		q := gen.New(tx)
		svc := s.WithDatabase(s.db.NewWithPgxTx(tx)).at(now)
		a, err := svc.lockIssued(ctx, q, mid.UUID(), customer, currency)
		if err != nil {
			return err
		}
		if a.queued {
			if moved, err := svc.closeEndedPeriods(ctx, q, a, a.now, billPeriodEnd); err != nil {
				return err
			} else if moved {
				billed = true
			}
		}
		subs, err := q.ListDueConsolidatedSubscriptionsForCustomer(ctx, gen.ListDueConsolidatedSubscriptionsForCustomerParams{
			MerchantID: mid.UUID(),
			CustomerID: customer,
			PeriodEnd:  now.UTC(),
		})
		if err != nil {
			return err
		}
		if len(subs) == 0 {
			return nil
		}
		// Find the earliest due boundary matching this currency.
		var periodEnd time.Time
		var periodStart time.Time
		for _, sub := range subs {
			if sub.PriceID == nil || sub.CurrentPeriodEndsAt == nil {
				continue
			}
			pr, perr := q.GetPriceByID(ctx, gen.GetPriceByIDParams{MerchantID: mid.UUID(), ID: *sub.PriceID})
			if perr != nil {
				if errors.Is(perr, pgx.ErrNoRows) {
					continue
				}
				return perr
			}
			if pr.Currency == nil || normalizeCurrency(*pr.Currency) != normalizeCurrency(currency) {
				continue
			}
			end := sub.CurrentPeriodEndsAt.UTC()
			if periodEnd.IsZero() || end.Before(periodEnd) {
				periodEnd = end
				if sub.CurrentPeriodStartsAt != nil {
					periodStart = sub.CurrentPeriodStartsAt.UTC()
				}
			}
		}
		if periodEnd.IsZero() {
			return nil
		}
		if a.draft == nil {
			if periodStart.IsZero() || !periodStart.Before(periodEnd) {
				periodStart, _, err = svc.PricingPeriod(ctx, q, mid.UUID(), customer, currency, periodEnd.Add(-time.Microsecond))
				if err != nil {
					return err
				}
			}
			last, err := lastIssuedUsageEnd(ctx, q, a)
			if err != nil {
				return err
			}
			periodStart = later(periodStart, last)
			if !periodEnd.After(periodStart) {
				periodStart = periodEnd.Add(-time.Microsecond)
			}
			if err := svc.openDraftFor(ctx, q, a, periodStart, periodEnd); err != nil {
				return err
			}
		}
		issueEnd := periodEnd
		if a.draft != nil && a.draft.PeriodEndsAt != nil && a.draft.PeriodEndsAt.After(issueEnd) {
			issueEnd = a.draft.PeriodEndsAt.UTC()
		}
		if a.draft != nil && a.draft.PeriodStartsAt != nil && !issueEnd.After(*a.draft.PeriodStartsAt) {
			issueEnd = a.draft.PeriodStartsAt.Add(time.Microsecond)
		}
		issued, err := svc.issueDraft(ctx, q, a, issueEnd, billPeriodEnd)
		if err != nil {
			return err
		}
		billed = billed || issued
		if a.queued {
			if err := svc.reschedule(ctx, q, a); err != nil {
				return err
			}
		}
		return nil
	})
	return billed, s.reportOverflow(ctx, err)
}

func (s *Service) attachConsolidatedLines(ctx context.Context, q *gen.Queries, a *usageAccount, end time.Time, mode billMode) error {
	if mode == billEarly || s.consolidateDraft == nil || a.draft == nil || a.draft.ReopensPaymentID != nil {
		return nil
	}
	res, err := s.consolidateDraft(ctx, q, ConsolidateDraftInput{
		MerchantID:     a.merchant,
		CustomerID:     a.customer,
		Currency:       a.currency,
		InvoiceID:      a.draft.ID,
		PeriodStartsAt: a.draft.PeriodStartsAt.UTC(),
		PeriodEndsAt:   end.UTC(),
		Now:            a.now,
	})
	if err != nil {
		return fmt.Errorf("consolidate usage draft %s: %w", a.draft.ID, err)
	}
	if res.AddedTotal <= 0 {
		return nil
	}
	drawn, err := s.drawConsolidatedCredit(ctx, q, a, a.draft.ID, res.Allocations)
	if err != nil {
		return err
	}
	addedDue := max(res.AddedTotal-drawn, 0)
	updated, err := usage.AddDraftAmounts(ctx, s.db.InTx(q), a.merchant, a.draft.ID, res.AddedTotal, addedDue, res.Tax, a.now)
	if err != nil {
		return err
	}
	a.draft = &updated
	return nil
}
