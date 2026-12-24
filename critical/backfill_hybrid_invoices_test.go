//go:build integration

package critical_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails"
	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
	"github.com/open-rails/openrails/internal/nmimock"
)

func TestBackfillAndHybridInvoices(t *testing.T) {
	t.Run("OR-J24-S258/closed-period-backfill-preview-apply-credit-note-and-discard", closedPeriodBackfillPreviewApplyCreditNoteAndDiscard)
	t.Run("OR-J24-S259/closed-period-backfill-positive-diff-adjustment-invoice-and-staged-events", closedPeriodBackfillPositiveDiffAndStagedEvents)
	t.Run("OR-J24-S260/consolidated-hybrid-invoice-subscription-usage-marc-scoped-credits-and-zero-usage", consolidatedHybridInvoiceSubscriptionUsageMARCAndZeroUsage)
	t.Run("OR-J24-S262/closed-period-backfill-refuses-stale-confirmation", closedPeriodBackfillRefusesStaleConfirmation)
	t.Run("OR-J24-S263/closed-period-backfill-refuses-partial-detail", closedPeriodBackfillRefusesPartialDetail)
	t.Run("OR-J24-S266/mixed-backfill-preview", mixedBackfillPreview)
}

func wrongSHA256Hex(actual string) string {
	if strings.HasPrefix(actual, "0") {
		return "1" + actual[1:]
	}
	return "0" + actual[1:]
}

// Default refuse mode blocks events targeting a closed usage period, while
// closed_period_mode=preview computes deterministic expected-vs-billed diffs
// for a backdated customer rate override without mutating the closed invoice,
// enforces expected_diff_digest + idempotent apply to emit a GAAP credit note
// on the paid closed invoice, and supports clean discard without artifacts.
func closedPeriodBackfillPreviewApplyCreditNoteAndDiscard(t *testing.T) {
	w := newWorld(t, calendarMonths)
	ctx := t.Context()

	earlyInMonth(w)
	now := w.clock.Now().UTC().Truncate(time.Microsecond)
	m1Start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	m2Start := time.Date(now.Year(), now.Month()+1, 1, 0, 0, 0, 0, time.UTC)
	tM1 := now

	usageMeter(t, w.alpha, 1_000_000)

	custA := billing.CustomerID(uuid.New())
	custB := billing.CustomerID(uuid.New())
	require.NoError(t, w.alpha.Customers().Ensure(ctx, []billing.CustomerID{custA, custB}))

	evA := usageInput(custA, "s258-m1-a", 100)
	evA.Timestamp = tM1
	evB := usageInput(custB, "s258-m1-b", 100)
	evB.Timestamp = tM1
	require.Empty(t, createEvents(t, w.alpha, evA, evB).Refused)

	fleet := quietFleet(t, w)
	nextMonth(w)
	postDays(t, fleet)

	invsA := periodUsageInvoices(t, w.alpha, custA)
	require.Len(t, invsA, 1)
	m1InvA := invsA[0]
	require.Equal(t, billing.InvoiceOriginUsage, m1InvA.Origin)
	require.Equal(t, billing.InvoiceOpen, m1InvA.Status)
	require.Equal(t, decUSD(100_000_000), m1InvA.Total)

	invsB := periodUsageInvoices(t, w.alpha, custB)
	require.Len(t, invsB, 1)
	m1InvB := invsB[0]
	require.Equal(t, billing.InvoiceOriginUsage, m1InvB.Origin)
	require.Equal(t, billing.InvoiceOpen, m1InvB.Status)
	require.Equal(t, decUSD(100_000_000), m1InvB.Total)

	// Settle Customer A's Month 1 usage invoice so a closed-period credit note
	// issues a wallet credit grant without mutating the closed paid invoice.
	payA, err := w.alpha.Payments().Create(ctx, billing.RecordExternalPaymentParams{
		InvoiceID:     m1InvA.ID,
		Amount:        decUSD(100_000_000),
		TransactionID: "s258-m1-a-wire",
	})
	require.NoError(t, err)
	require.Equal(t, billing.PaymentSucceeded, payA.Status)

	paidInvA, err := w.alpha.Invoices().Get(ctx, m1InvA.ID)
	require.NoError(t, err)
	require.Equal(t, billing.InvoicePaid, paidInvA.Status)

	// Default closed_period_mode (refuse) still refuses events in Month 1 with 409 usage_period_closed.
	refuseEv := usageInput(custA, "s258-refused-m1", 10)
	refuseEv.Timestamp = tM1.Add(time.Minute)
	bfRefuse, err := w.alpha.Usage().CreateBackfill(ctx, billing.CreateUsageBackfillParams{
		Reason: "default refuse mode check",
		Events: []billing.UsageEvent{refuseEv},
	}, openrails.WithIdempotencyKey("s258-refuse"))
	require.NoError(t, err)
	require.Equal(t, billing.UsageBackfillCompleted, bfRefuse.Status)
	require.Equal(t, billing.UsageBackfillClosedPeriodRefuse, bfRefuse.ClosedPeriodMode)
	require.Equal(t, 0, bfRefuse.AcceptedCount)
	require.Equal(t, 1, bfRefuse.RefusedCount)
	require.Len(t, bfRefuse.Refused, 1)
	require.Equal(t, http.StatusConflict, bfRefuse.Refused[0].Status)
	require.NotNil(t, bfRefuse.Refused[0].Error)
	require.Equal(t, billing.CodeUsagePeriodClosed, bfRefuse.Refused[0].Error.Code)

	// Create a backdated customer rate override ($0.70/unit effective over Month 1 -> overbilled by $30).
	ovA, err := w.alpha.Customers().CreatePriceOverride(ctx, custA, billing.CreateCustomerPriceOverrideParams{
		MeterKey: "compute",
		Currency: "USD",
		Pricing: catalog.RatePrice{
			Model:   catalog.ModelPerUnit,
			PerUnit: &catalog.PerUnitPrice{UnitAmount: decUSD(700_000), DivideBy: 1},
		},
		EffectiveFrom:  m1Start,
		EffectiveUntil: &m2Start,
		Reason:         ptr("retroactive customer rate override"),
	})
	require.NoError(t, err)
	require.False(t, ovA.ID.IsZero())

	// Submit closed_period_mode=preview re-rating over Month 1 for Customer A.
	bfA, err := w.alpha.Usage().CreateBackfill(ctx, billing.CreateUsageBackfillParams{
		Reason:           "re-rate month 1 under backdated override",
		ClosedPeriodMode: billing.UsageBackfillClosedPeriodPreview,
		WindowFrom:       &m1Start,
		WindowTo:         &m2Start,
		CustomerIDs:      []billing.CustomerID{custA},
	}, openrails.WithIdempotencyKey("s258-preview-a"))
	require.NoError(t, err)
	require.Equal(t, billing.UsageBackfillPendingConfirmation, bfA.Status)
	require.Equal(t, billing.UsageBackfillClosedPeriodPreview, bfA.ClosedPeriodMode)
	require.NotNil(t, bfA.DiffDigest)
	require.Len(t, *bfA.DiffDigest, 64)
	require.Nil(t, bfA.ConfirmedAt)
	require.Nil(t, bfA.DiscardedAt)
	require.Len(t, bfA.Diffs, 1)

	diffA := bfA.Diffs[0]
	require.Equal(t, custA, diffA.CustomerID)
	require.Equal(t, m1InvA.ID, diffA.TargetInvoiceID)
	require.Equal(t, decUSD(100_000_000), diffA.BilledAmount)
	require.Equal(t, decUSD(70_000_000), diffA.ExpectedAmount)
	require.Equal(t, decUSD(-30_000_000), diffA.DiffAmount)
	require.Equal(t, billing.UsageBackfillDiffCreditNote, diffA.Resolution)
	require.Nil(t, diffA.AppliedAt)
	require.Nil(t, diffA.CreditNoteID)
	require.Nil(t, diffA.AdjustmentInvoiceID)
	hasOverrideLine := false
	for _, dl := range diffA.Lines {
		if dl.CustomerPriceOverrideID != nil && *dl.CustomerPriceOverrideID == ovA.ID {
			require.Equal(t, decUSD(70_000_000), dl.ExpectedAmount)
			hasOverrideLine = true
		}
	}
	require.True(t, hasOverrideLine, "backfill diff lines must reference the backdated customer_price_override_id")

	// Preview must leave Month 1's closed invoice strictly untouched and emit no credit notes.
	stillInvA, err := w.alpha.Invoices().Get(ctx, m1InvA.ID)
	require.NoError(t, err)
	require.Equal(t, billing.InvoicePaid, stillInvA.Status)
	require.Equal(t, decUSD(100_000_000), stillInvA.Total)
	require.Equal(t, decUSD(0), stillInvA.AmountDue)
	require.Empty(t, collect(t, w.alpha.CreditNotes().List(ctx, billing.CreditNoteListParams{InvoiceID: m1InvA.ID})))

	// Stale / mismatched expected_diff_digest guard must fail with 409 resource_conflict.
	_, err = w.alpha.Usage().ApplyBackfill(ctx, bfA.ID, billing.ApplyUsageBackfillParams{
		ExpectedDiffDigest: wrongSHA256Hex(*bfA.DiffDigest),
	}, openrails.WithIdempotencyKey("s258-apply-wrong-digest"))
	requireStatusCode(t, err, http.StatusConflict, billing.CodeResourceConflict)

	stillPending, err := w.alpha.Usage().GetBackfill(ctx, bfA.ID)
	require.NoError(t, err)
	require.Equal(t, billing.UsageBackfillPendingConfirmation, stillPending.Status)
	require.Nil(t, stillPending.ConfirmedAt)

	// Apply with the exact diff_digest and Idempotency-Key.
	appliedA, err := w.alpha.Usage().ApplyBackfill(ctx, bfA.ID, billing.ApplyUsageBackfillParams{
		ExpectedDiffDigest: *bfA.DiffDigest,
	}, openrails.WithIdempotencyKey("s258-apply-a"))
	require.NoError(t, err)
	require.Equal(t, billing.UsageBackfillCompleted, appliedA.Status)
	require.NotNil(t, appliedA.ConfirmedAt)
	require.Len(t, appliedA.Diffs, 1)
	require.NotNil(t, appliedA.Diffs[0].AppliedAt)
	require.NotNil(t, appliedA.Diffs[0].CreditNoteID)
	require.Nil(t, appliedA.Diffs[0].AdjustmentInvoiceID)

	cnA, err := w.alpha.CreditNotes().Get(ctx, *appliedA.Diffs[0].CreditNoteID)
	require.NoError(t, err)
	require.Equal(t, m1InvA.ID, cnA.InvoiceID)
	require.Equal(t, custA, cnA.CustomerID)
	require.Equal(t, decUSD(30_000_000), cnA.Total)
	require.Equal(t, decUSD(30_000_000), cnA.CreditAmount)
	require.Equal(t, decUSD(0), cnA.AppliedToInvoiceAmount)
	require.NotNil(t, cnA.CreditGrantID)

	balA, err := invoke[*billing.CreditBalance](ctx, w.alpha, "GetCreditBalance", custA, billing.GetCreditBalanceParams{Currency: "USD"})
	require.NoError(t, err)
	require.Equal(t, decUSD(30_000_000), balA.Balance)

	// Closed Month 1 invoice remains immutable.
	afterInvA, err := w.alpha.Invoices().Get(ctx, m1InvA.ID)
	require.NoError(t, err)
	require.Equal(t, billing.InvoicePaid, afterInvA.Status)
	require.Equal(t, decUSD(100_000_000), afterInvA.Total)

	// Idempotent replay with the same key and digest returns the applied result without emitting a second credit note.
	replayedA, err := w.alpha.Usage().ApplyBackfill(ctx, bfA.ID, billing.ApplyUsageBackfillParams{
		ExpectedDiffDigest: *bfA.DiffDigest,
	}, openrails.WithIdempotencyKey("s258-apply-a"))
	require.NoError(t, err)
	require.Equal(t, billing.UsageBackfillCompleted, replayedA.Status)
	require.Len(t, replayedA.Diffs, 1)
	require.NotNil(t, replayedA.Diffs[0].CreditNoteID)
	require.Equal(t, *appliedA.Diffs[0].CreditNoteID, *replayedA.Diffs[0].CreditNoteID)
	require.Len(t, collect(t, w.alpha.CreditNotes().List(ctx, billing.CreditNoteListParams{InvoiceID: m1InvA.ID})), 1)

	// Discard path (Customer B): preview a closed-period diff, discard it, and confirm no artifact or subsequent apply is possible.
	_, err = w.alpha.Customers().CreatePriceOverride(ctx, custB, billing.CreateCustomerPriceOverrideParams{
		MeterKey: "compute",
		Currency: "USD",
		Pricing: catalog.RatePrice{
			Model:   catalog.ModelPerUnit,
			PerUnit: &catalog.PerUnitPrice{UnitAmount: decUSD(700_000), DivideBy: 1},
		},
		EffectiveFrom:  m1Start,
		EffectiveUntil: &m2Start,
		Reason:         ptr("override for discarded preview"),
	})
	require.NoError(t, err)

	bfB, err := w.alpha.Usage().CreateBackfill(ctx, billing.CreateUsageBackfillParams{
		Reason:           "preview to be discarded",
		ClosedPeriodMode: billing.UsageBackfillClosedPeriodPreview,
		WindowFrom:       &m1Start,
		WindowTo:         &m2Start,
		CustomerIDs:      []billing.CustomerID{custB},
	}, openrails.WithIdempotencyKey("s258-preview-b"))
	require.NoError(t, err)
	require.Equal(t, billing.UsageBackfillPendingConfirmation, bfB.Status)
	require.NotNil(t, bfB.DiffDigest)
	require.Len(t, bfB.Diffs, 1)
	require.Equal(t, decUSD(-30_000_000), bfB.Diffs[0].DiffAmount)

	discardedB, err := w.alpha.Usage().DiscardBackfill(ctx, bfB.ID, billing.DiscardUsageBackfillParams{
		Reason: "operator cancelled preview",
	})
	require.NoError(t, err)
	require.Equal(t, billing.UsageBackfillDiscarded, discardedB.Status)
	require.NotNil(t, discardedB.DiscardedAt)
	require.Nil(t, discardedB.ConfirmedAt)
	require.Empty(t, collect(t, w.alpha.CreditNotes().List(ctx, billing.CreditNoteListParams{InvoiceID: m1InvB.ID})))

	merchantInvsB, err := invoke[*billing.ListPage[billing.Invoice]](ctx, w.alpha, "ListInvoices", billing.InvoiceListParams{
		CustomerID: custB,
		Origin:     billing.InvoiceOriginMerchant,
	})
	require.NoError(t, err)
	require.Empty(t, merchantInvsB.Items)

	_, err = w.alpha.Usage().ApplyBackfill(ctx, bfB.ID, billing.ApplyUsageBackfillParams{
		ExpectedDiffDigest: *bfB.DiffDigest,
	}, openrails.WithIdempotencyKey("s258-apply-discarded"))
	requireStatusCode(t, err, http.StatusConflict, billing.CodeResourceConflict)

	booksAudited(t, w)
}

// Late-arriving events for a closed month submitted under closed_period_mode=preview
// stage without mutating ClickHouse or invoices, emit a finalized merchant adjustment
// invoice on apply, and advance billing.usage_totals so Month 2 never double-bills
// the committed historical Month 1 events.
func closedPeriodBackfillPositiveDiffAndStagedEvents(t *testing.T) {
	w := newWorld(t, calendarMonths)
	ctx := t.Context()

	earlyInMonth(w)
	tM1 := w.clock.Now().UTC().Truncate(time.Microsecond)

	usageMeter(t, w.alpha, 1_000_000)

	customer := billing.CustomerID(uuid.New())
	require.NoError(t, w.alpha.Customers().Ensure(ctx, []billing.CustomerID{customer}))

	ev1 := usageInput(customer, "s259-m1-50", 50)
	ev1.Timestamp = tM1
	require.Empty(t, createEvents(t, w.alpha, ev1).Refused)

	fleet := quietFleet(t, w)
	nextMonth(w)
	postDays(t, fleet)

	m1Invs := periodUsageInvoices(t, w.alpha, customer)
	require.Len(t, m1Invs, 1)
	m1Inv := m1Invs[0]
	require.Equal(t, billing.InvoiceOriginUsage, m1Inv.Origin)
	require.Equal(t, billing.InvoiceOpen, m1Inv.Status)
	require.Equal(t, decUSD(50_000_000), m1Inv.Total)
	require.Equal(t, billedUsage{Requests: 1, Quantity: qty("50"), PeriodQuantity: qty("50")}, readUsage(t, w, w.alpha.MerchantID()))

	// Submit +30 late-arriving Month 1 units under closed_period_mode=preview.
	lateEv := usageInput(customer, "s259-m1-late-30", 30)
	lateEv.Timestamp = tM1.Add(time.Hour)
	bf, err := w.alpha.Usage().CreateBackfill(ctx, billing.CreateUsageBackfillParams{
		Reason:           "late arriving month 1 usage events",
		ClosedPeriodMode: billing.UsageBackfillClosedPeriodPreview,
		Events:           []billing.UsageEvent{lateEv},
	}, openrails.WithIdempotencyKey("s259-preview"))
	require.NoError(t, err)
	require.Equal(t, billing.UsageBackfillPendingConfirmation, bf.Status)
	require.NotNil(t, bf.DiffDigest)
	require.Len(t, *bf.DiffDigest, 64)
	require.Len(t, bf.Diffs, 1)

	diff := bf.Diffs[0]
	require.Equal(t, m1Inv.ID, diff.TargetInvoiceID)
	require.Equal(t, decUSD(50_000_000), diff.BilledAmount)
	require.Equal(t, decUSD(80_000_000), diff.ExpectedAmount)
	require.Equal(t, decUSD(30_000_000), diff.DiffAmount)
	require.Equal(t, billing.UsageBackfillDiffAdjustmentInvoice, diff.Resolution)
	require.Nil(t, diff.AppliedAt)
	require.Nil(t, diff.AdjustmentInvoiceID)
	require.Nil(t, diff.CreditNoteID)

	// Preview must NOT write staged events to ClickHouse or issue an adjustment invoice yet.
	require.Equal(t, billedUsage{Requests: 1, Quantity: qty("50"), PeriodQuantity: qty("50")}, readUsage(t, w, w.alpha.MerchantID()))
	merchantBefore, err := invoke[*billing.ListPage[billing.Invoice]](ctx, w.alpha, "ListInvoices", billing.InvoiceListParams{
		CustomerID: customer,
		Origin:     billing.InvoiceOriginMerchant,
	})
	require.NoError(t, err)
	require.Empty(t, merchantBefore.Items)

	// Apply the previewed backfill with the exact diff_digest.
	applied, err := w.alpha.Usage().ApplyBackfill(ctx, bf.ID, billing.ApplyUsageBackfillParams{
		ExpectedDiffDigest: *bf.DiffDigest,
	}, openrails.WithIdempotencyKey("s259-apply"))
	require.NoError(t, err)
	require.Equal(t, billing.UsageBackfillCompleted, applied.Status)
	require.NotNil(t, applied.ConfirmedAt)
	require.Len(t, applied.Diffs, 1)
	require.NotNil(t, applied.Diffs[0].AppliedAt)
	require.NotNil(t, applied.Diffs[0].AdjustmentInvoiceID)
	require.Nil(t, applied.Diffs[0].CreditNoteID)

	adjInv, err := w.alpha.Invoices().Get(ctx, *applied.Diffs[0].AdjustmentInvoiceID)
	require.NoError(t, err)
	require.Equal(t, billing.InvoiceOriginMerchant, adjInv.Origin)
	require.Equal(t, billing.InvoiceOpen, adjInv.Status)
	require.Equal(t, decUSD(30_000_000), adjInv.Total)
	require.Equal(t, bf.ID.String(), adjInv.Metadata["backfill_id"])
	require.Equal(t, applied.Diffs[0].ID.String(), adjInv.Metadata["backfill_diff_id"])
	require.Equal(t, m1Inv.ID.String(), adjInv.Metadata["target_invoice_id"])

	// Staged Month 1 events are now committed to ClickHouse for future audits.
	require.Equal(t, billedUsage{Requests: 2, Quantity: qty("80"), PeriodQuantity: qty("80")}, readUsage(t, w, w.alpha.MerchantID()))

	// Record 10 units of Month 2 usage and close Month 2: Month 2 must bill ONLY $10,
	// proving AddUsagePositions kept billing.usage_totals in sync with ClickHouse.
	m2Ev := usageInput(customer, "s259-m2-10", 10)
	m2Ev.Timestamp = w.clock.Now().UTC().Add(time.Minute)
	require.Empty(t, createEvents(t, w.alpha, m2Ev).Refused)

	nextMonth(w)
	postDays(t, fleet)

	allUsageInvs := periodUsageInvoices(t, w.alpha, customer)
	require.Len(t, allUsageInvs, 2)
	require.Equal(t, m1Inv.ID, allUsageInvs[0].ID)
	require.Equal(t, decUSD(50_000_000), allUsageInvs[0].Total)
	require.Equal(t, billing.InvoiceOpen, allUsageInvs[1].Status)
	require.Equal(t, decUSD(10_000_000), allUsageInvs[1].Total, "Month 2 must bill only $10 without double-billing the +30 Month 1 staged events")

	booksAudited(t, w)
}

func closedPeriodBackfillRefusesStaleConfirmation(t *testing.T) {
	w := newWorld(t, calendarMonths)
	ctx := t.Context()
	earlyInMonth(w)
	usageMeter(t, w.alpha, 1_000_000)
	customer := billing.CustomerID(uuid.New())
	require.NoError(t, w.alpha.Customers().Ensure(ctx, []billing.CustomerID{customer}))
	initial := usageInput(customer, "s262-initial", 50)
	initial.Timestamp = w.clock.Now().UTC().Truncate(time.Microsecond)
	require.Empty(t, createEvents(t, w.alpha, initial).Refused)
	fleet := quietFleet(t, w)
	nextMonth(w)
	postDays(t, fleet)
	statements := periodUsageInvoices(t, w.alpha, customer)
	require.Len(t, statements, 1)
	require.Equal(t, billing.InvoiceOpen, statements[0].Status)
	require.Equal(t, decUSD(50_000_000), statements[0].Total)

	late := usageInput(customer, "s262-late", 30)
	late.Timestamp = initial.Timestamp.Add(time.Hour)
	preview := func(key string) *billing.UsageBackfill {
		bf, err := w.alpha.Usage().CreateBackfill(ctx, billing.CreateUsageBackfillParams{
			Reason:           "late usage",
			ClosedPeriodMode: billing.UsageBackfillClosedPeriodPreview,
			Events:           []billing.UsageEvent{late},
		}, openrails.WithIdempotencyKey(key))
		require.NoError(t, err)
		require.Equal(t, billing.UsageBackfillPendingConfirmation, bf.Status)
		require.NotNil(t, bf.DiffDigest)
		require.Len(t, bf.Diffs, 1)
		require.Equal(t, statements[0].ID, bf.Diffs[0].TargetInvoiceID)
		require.Equal(t, decUSD(50_000_000), bf.Diffs[0].BilledAmount)
		require.Equal(t, decUSD(30_000_000), bf.Diffs[0].DiffAmount)
		return bf
	}
	first, second := preview("s262-preview-first"), preview("s262-preview-second")
	require.NotEqual(t, first.ID, second.ID)
	apply := func(bf *billing.UsageBackfill, key string) (*billing.UsageBackfill, error) {
		return w.alpha.Usage().ApplyBackfill(ctx, bf.ID, billing.ApplyUsageBackfillParams{
			ExpectedDiffDigest: *bf.DiffDigest,
		}, openrails.WithIdempotencyKey(key))
	}
	applied, err := apply(first, "s262-apply-first")
	require.NoError(t, err)
	require.Equal(t, billing.UsageBackfillCompleted, applied.Status)
	require.NotNil(t, applied.Diffs[0].AdjustmentInvoiceID)
	_, conflict := apply(second, "s262-apply-second")

	adjustments, err := invoke[*billing.ListPage[billing.Invoice]](ctx, w.alpha, "ListInvoices", billing.InvoiceListParams{
		CustomerID: customer,
		Origin:     billing.InvoiceOriginMerchant,
	})
	require.NoError(t, err)
	if assert.Len(t, adjustments.Items, 1, "the two previews must produce only one adjustment invoice") {
		require.Equal(t, *applied.Diffs[0].AdjustmentInvoiceID, adjustments.Items[0].ID)
		require.Equal(t, decUSD(30_000_000), adjustments.Items[0].Total)
	}
	requireStatusCode(t, conflict, http.StatusConflict, billing.CodeResourceConflict)
	require.ErrorContains(t, conflict, "preview again")
}

// An engine-owned monthly subscription with consolidate_with_usage=true attaches
// its aligned renewal and a postpaid MARC shortfall true-up onto one period
// origin='usage' hybrid invoice while respecting scoped credits (usage-only
// credit pays metered usage + MARC true-up but never the subscription line),
// splits UsageRevenue vs SubscriptionRevenue cleanly with zero double-counting,
// refuses consolidate_with_usage=true on provider-owned subscriptions, and still
// wakes up to issue a consolidated bill in a zero-usage month.
func consolidatedHybridInvoiceSubscriptionUsageMARCAndZeroUsage(t *testing.T) {
	// Verify provider-owned subscriptions strictly refuse consolidate_with_usage=true.
	sa, _, stripeSub := stripeMembership(t)
	_, err := sa.alpha.Subscriptions().Update(t.Context(), stripeSub.ID, billing.UpdateSubscriptionParams{
		ConsolidateWithUsage: ptr(true),
	})
	requireStatusCode(t, err, http.StatusBadRequest, billing.CodeInvalidParam)

	a, journal := newNMIWorld(t, calendarMonths, withRedis(t))
	ctx := t.Context()

	// Align clock to exact 1st of next UTC month so the monthly engine subscription,
	// calendar-month usage period, and postpaid MARC installments share exact boundaries.
	now := a.clock.Now().UTC()
	m1Start := time.Date(now.Year(), now.Month()+1, 1, 0, 0, 0, 0, time.UTC)
	m2Start := time.Date(m1Start.Year(), m1Start.Month()+1, 1, 0, 0, 0, 0, time.UTC)
	m3Start := time.Date(m1Start.Year(), m1Start.Month()+2, 1, 0, 0, 0, 0, time.UTC)
	m1Month := m1Start.Format("2006-01")
	m2Month := m2Start.Format("2006-01")
	a.clock.advanceTo(m1Start)

	// Create a $20/mo engine-owned NMI subscription for Alice starting at m1Start.
	subProd, err := invoke[*billing.Product](ctx, a.alpha, "CreateProduct", billing.CreateProductParams{
		Key:          "hybrid-pro-monthly",
		DisplayName:  "Pro Monthly",
		Entitlements: []string{"hybrid:pro"},
	})
	require.NoError(t, err)
	subPrice, err := invoke[*billing.Price](ctx, a.alpha, "CreatePrice", billing.CreatePriceParams{
		ProductID: subProd.ID,
		Key:       "hybrid-pro-20",
		Currency:  "USD",
		Kind:      "fixed",
		FixedPriceTerms: &billing.FixedPriceTerms{
			UnitAmount:            decUSD(20_000_000),
			BillingIntervalMonths: ptr(1),
		},
	})
	require.NoError(t, err)

	cardToken := journal.core.Tokenize(nmimock.Card{Brand: "visa", Last4: "4242"})
	status, raw := a.request(t, http.MethodPost, "/v1/me/checkout-sessions", a.aliceToken, billing.CreateMyCheckoutSessionParams{
		Lines:         []billing.LineParams{{PriceID: subPrice.ID}},
		ExpectedTotal: ptr(decUSD(20_000_000)),
		Reusable:      ptr(true),
		Payment:       &billing.PaymentParams{Token: cardToken, BillingDetails: billedTo("US", "10001")},
	}, map[string]string{"Idempotency-Key": "s260-sub-enroll"})
	require.Equal(t, http.StatusCreated, status, string(raw))
	initInv := paidCheckoutInvoice(t, a, raw)
	require.Equal(t, billing.InvoicePaid, initInv.Status)
	require.NotNil(t, initInv.Lines[0].SubscriptionID)

	sub, err := a.alpha.Subscriptions().Get(ctx, *initInv.Lines[0].SubscriptionID)
	require.NoError(t, err)
	require.Equal(t, billing.CollectionPolicyEngine, sub.CollectionPolicy)
	require.False(t, sub.ConsolidateWithUsage)
	require.NotNil(t, sub.CurrentPeriodStartsAt)
	require.NotNil(t, sub.CurrentPeriodEndsAt)
	sameInstant(t, m1Start, *sub.CurrentPeriodStartsAt)
	sameInstant(t, m2Start, *sub.CurrentPeriodEndsAt)

	sub, err = a.alpha.Subscriptions().Update(ctx, sub.ID, billing.UpdateSubscriptionParams{
		ConsolidateWithUsage: ptr(true),
	})
	require.NoError(t, err)
	require.True(t, sub.ConsolidateWithUsage)

	aliceID := sub.CustomerID

	// Set up $1/unit compute meter.
	usageMeter(t, a.alpha, 1_000_000)

	// Fund Alice with a $100 paid credit grant scoped strictly to applicable_origins=["usage"]
	// (via a $100 prepaid commit paid immediately) so it covers metered usage ($30) and
	// usage-origin postpaid MARC true-ups ($20 in Month 1, $50 in Month 2) while NEVER paying
	// the attached $20 subscription renewal line, and carries real $100 paid basis for ASC 606.
	prepaidCommit, err := a.alpha.Commits().Create(ctx, billing.CreateCommitParams{
		CustomerID:        aliceID,
		Kind:              billing.CommitKindPrepaid,
		Currency:          "USD",
		TotalAmount:       decUSD(100_000_000),
		CreditAmount:      ptr(decUSD(100_000_000)),
		GrantOn:           billing.CommitGrantOnPaid,
		ApplicableOrigins: []billing.InvoiceOrigin{billing.InvoiceOriginUsage},
		CollectionMethod:  billing.CollectSendInvoice,
		NetTermsDays:      ptr(30),
		StartsAt:          m1Start,
		EndsAt:            m3Start.AddDate(0, 6, 0),
		InstallmentCount:  1,
	}, openrails.WithIdempotencyKey("s260-prepaid-usage-credit"))
	require.NoError(t, err)
	require.Len(t, prepaidCommit.Installments, 1)
	require.NotNil(t, prepaidCommit.Installments[0].InvoiceID)

	payPrepaid, err := a.alpha.Payments().Create(ctx, billing.RecordExternalPaymentParams{
		InvoiceID:     *prepaidCommit.Installments[0].InvoiceID,
		Amount:        decUSD(100_000_000),
		TransactionID: "s260-prepaid-wire",
	})
	require.NoError(t, err)
	require.Equal(t, billing.PaymentSucceeded, payPrepaid.Status)

	prepaidCommit, err = a.alpha.Commits().Get(ctx, prepaidCommit.ID)
	require.NoError(t, err)
	require.NotNil(t, prepaidCommit.Installments[0].CreditGrantID)
	usageGrantID := *prepaidCommit.Installments[0].CreditGrantID

	// Create a 2-period postpaid MARC ($50/mo minimum on meter "compute").
	marc, err := a.alpha.Commits().Create(ctx, billing.CreateCommitParams{
		CustomerID:          aliceID,
		Kind:                billing.CommitKindPostpaid,
		Currency:            "USD",
		TotalAmount:         decUSD(100_000_000),
		ApplicableMeterKeys: []string{"compute"},
		CollectionMethod:    billing.CollectSendInvoice,
		NetTermsDays:        ptr(30),
		StartsAt:            m1Start,
		EndsAt:              m3Start,
		Installments: []billing.CreateCommitInstallmentParams{
			{
				PeriodStartsAt: m1Start,
				PeriodEndsAt:   m2Start,
				DueAt:          ptr(m2Start.Add(2 * time.Hour)),
				InvoiceAmount:  decUSD(50_000_000),
			},
			{
				PeriodStartsAt: m2Start,
				PeriodEndsAt:   m3Start,
				DueAt:          ptr(m3Start.Add(2 * time.Hour)),
				InvoiceAmount:  decUSD(50_000_000),
			},
		},
	}, openrails.WithIdempotencyKey("s260-postpaid-marc"))
	require.NoError(t, err)
	require.Len(t, marc.Installments, 2)

	// Month 1: emit $30 of metered compute usage (below $50 MARC -> $20 shortfall).
	a.clock.advanceTo(m1Start.Add(24 * time.Hour))
	m1Ev := usageInput(aliceID, "s260-m1-compute-30", 30)
	m1Ev.Timestamp = a.clock.Now().UTC()
	require.Empty(t, createEvents(t, a.alpha, m1Ev).Refused)

	fleet := quietFleet(t, a.world)
	nextMonth(a.world)
	postDays(t, fleet)

	// Engine renewal scanner must have skipped the consolidate_with_usage=true subscription:
	// ZERO standalone origin='subscription' invoices!
	subInvs, err := invoke[*billing.ListPage[billing.Invoice]](ctx, a.alpha, "ListInvoices", billing.InvoiceListParams{
		CustomerID: aliceID,
		Origin:     billing.InvoiceOriginSubscription,
	})
	require.NoError(t, err)
	require.Empty(t, subInvs.Items, "consolidate_with_usage=true must not issue a standalone subscription renewal invoice")

	// Customer A receives ONE origin='usage' hybrid invoice totaling $70:
	// $30 usage + $20 Month 2 subscription renewal + $20 Month 1 MARC shortfall true-up.
	// The usage-only credit pays $50 ($30 usage + $20 MARC true-up), leaving $20 due for the subscription line.
	usageInvs := periodUsageInvoices(t, a.alpha, aliceID)
	require.Len(t, usageInvs, 1)
	m1Hybrid := usageInvs[0]
	require.Equal(t, billing.InvoiceOriginUsage, m1Hybrid.Origin)
	require.Equal(t, billing.InvoiceOpen, m1Hybrid.Status)
	require.Equal(t, decUSD(70_000_000), m1Hybrid.Total)
	require.Equal(t, decUSD(20_000_000), m1Hybrid.AmountDue, "usage-only credit must NOT pay the attached $20 subscription renewal line")

	var sawUsageLine, sawSubLine, sawTrueupLine bool
	for _, line := range m1Hybrid.Lines {
		switch {
		case line.Usage != nil && line.Usage.MeterKey != nil && *line.Usage.MeterKey == "compute":
			require.Equal(t, decUSD(30_000_000), line.Amount)
			sawUsageLine = true
		case line.SubscriptionID != nil && *line.SubscriptionID == sub.ID:
			require.Equal(t, decUSD(20_000_000), line.Amount)
			sawSubLine = true
		case line.Amount == decUSD(20_000_000) && line.SubscriptionID == nil && line.Usage == nil:
			sawTrueupLine = true
		}
	}
	require.True(t, sawUsageLine, "hybrid invoice must carry $30 compute usage line")
	require.True(t, sawSubLine, "hybrid invoice must carry $20 consolidated subscription renewal line")
	require.True(t, sawTrueupLine, "hybrid invoice must carry $20 MARC shortfall true-up line")

	// Verify grant spent exactly $50 ($30 usage + $20 MARC true-up), leaving $50 remaining.
	gotGrant, err := invoke[*billing.CreditGrant](ctx, a.alpha, "GetCreditGrant", usageGrantID)
	require.NoError(t, err)
	require.Equal(t, decUSD(50_000_000), gotGrant.SpentAmount)
	require.Equal(t, decUSD(50_000_000), gotGrant.RemainingAmount)

	// Subscription period advanced to [m2Start, m3Start).
	sub, err = a.alpha.Subscriptions().Get(ctx, sub.ID)
	require.NoError(t, err)
	require.NotNil(t, sub.CurrentPeriodStartsAt)
	require.NotNil(t, sub.CurrentPeriodEndsAt)
	sameInstant(t, m2Start, *sub.CurrentPeriodStartsAt)
	sameInstant(t, m3Start, *sub.CurrentPeriodEndsAt)

	// Postpaid MARC Installment 1 is attached to the hybrid usage invoice.
	marc, err = a.alpha.Commits().Get(ctx, marc.ID)
	require.NoError(t, err)
	require.Equal(t, billing.CommitInstallmentInvoiced, marc.Installments[0].Status)
	require.NotNil(t, marc.Installments[0].InvoiceID)
	require.Equal(t, m1Hybrid.ID, *marc.Installments[0].InvoiceID)
	require.NotNil(t, marc.Installments[0].QualifiedSpend)
	require.Equal(t, decUSD(30_000_000), *marc.Installments[0].QualifiedSpend)
	require.NotNil(t, marc.Installments[0].ShortfallAmount)
	require.Equal(t, decUSD(20_000_000), *marc.Installments[0].ShortfallAmount)

	// Pay the $20 remaining due on the Month 1 consolidated hybrid invoice.
	payHybrid1, err := a.alpha.Payments().Create(ctx, billing.RecordExternalPaymentParams{
		InvoiceID:     m1Hybrid.ID,
		Amount:        decUSD(20_000_000),
		TransactionID: "s260-m1-hybrid-wire",
	})
	require.NoError(t, err)
	require.Equal(t, billing.PaymentSucceeded, payHybrid1.Status)

	paidHybrid1, err := a.alpha.Invoices().Get(ctx, m1Hybrid.ID)
	require.NoError(t, err)
	require.Equal(t, billing.InvoicePaid, paidHybrid1.Status)
	require.Equal(t, decUSD(0), paidHybrid1.AmountDue)

	marc, err = a.alpha.Commits().Get(ctx, marc.ID)
	require.NoError(t, err)
	require.Equal(t, billing.CommitInstallmentCompleted, marc.Installments[0].Status)

	// Month 2 (zero-usage month wakeup!): emit ZERO usage events, advance past Month 2 end, and run billing_pass.
	nextMonth(a.world)
	postDays(t, fleet)

	// Still ZERO standalone subscription renewal invoices.
	subInvs, err = invoke[*billing.ListPage[billing.Invoice]](ctx, a.alpha, "ListInvoices", billing.InvoiceListParams{
		CustomerID: aliceID,
		Origin:     billing.InvoiceOriginSubscription,
	})
	require.NoError(t, err)
	require.Empty(t, subInvs.Items, "zero-usage Month 2 must still consolidate onto origin='usage', never a standalone subscription invoice")

	// BillDueConsolidatedAccount woke up and issued a Month 2 consolidated origin='usage' invoice
	// carrying the $20 Month 2 subscription renewal line + $50 Month 2 MARC shortfall true-up.
	usageInvs = periodUsageInvoices(t, a.alpha, aliceID)
	require.Len(t, usageInvs, 2)
	m2Hybrid := usageInvs[1]
	require.Equal(t, billing.InvoiceOriginUsage, m2Hybrid.Origin)
	require.Equal(t, billing.InvoiceOpen, m2Hybrid.Status)
	require.Equal(t, decUSD(70_000_000), m2Hybrid.Total, "zero-usage Month 2 hybrid invoice must carry $20 sub renewal + $50 MARC shortfall")
	require.Equal(t, decUSD(20_000_000), m2Hybrid.AmountDue, "usage-only credit must leave the $20 Month 2 subscription line due")

	var sawM2SubLine, sawM2TrueupLine bool
	for _, line := range m2Hybrid.Lines {
		switch {
		case line.SubscriptionID != nil && *line.SubscriptionID == sub.ID:
			require.Equal(t, decUSD(20_000_000), line.Amount)
			sawM2SubLine = true
		case line.Amount == decUSD(50_000_000) && line.SubscriptionID == nil && line.Usage == nil:
			sawM2TrueupLine = true
		}
	}
	require.True(t, sawM2SubLine, "zero-usage Month 2 hybrid invoice must carry the $20 subscription renewal line")
	require.True(t, sawM2TrueupLine, "zero-usage Month 2 hybrid invoice must carry the $50 MARC shortfall true-up line")

	// Verify revenue split across Month 1 & Month 2 before paying Month 2's invoice:
	// - UsageRevenue: $30 (Month 1 metered usage only — zero double-counting of sub or MARC lines!)
	// - SubscriptionRevenue: $40 ($20 Month 1 initial + $20 Month 2 consolidated renewal!)
	// - OneTimeRevenue: $20 (Month 1 MARC shortfall true-up!)
	rev := revenueIn(t, a.alpha, window(a.world), "USD")
	require.EqualValues(t, 30_000_000, rev["usage_revenue"], "UsageRevenue must count only the $30 metered usage")
	require.EqualValues(t, 40_000_000, rev["subscription_revenue"], "SubscriptionRevenue must count $20 initial + $20 consolidated renewal")
	require.EqualValues(t, 20_000_000, rev["one_time_revenue"], "OneTimeRevenue must count the $20 Month 1 MARC shortfall true-up")

	m1Figs := commitReportFiguresUSD(t, a.alpha, m1Month)
	require.EqualValues(t, 30_000_000, m1Figs[billing.RevenueFigureUsageRevenue])
	require.EqualValues(t, 20_000_000, m1Figs[billing.RevenueFigureSubscriptionRevenue])

	m2Figs := commitReportFiguresUSD(t, a.alpha, m2Month)
	require.EqualValues(t, 0, m2Figs[billing.RevenueFigureUsageRevenue])
	require.EqualValues(t, 20_000_000, m2Figs[billing.RevenueFigureSubscriptionRevenue])
	require.EqualValues(t, 20_000_000, m2Figs[billing.RevenueFigureOneTimeRevenue])

	// Pay Month 2's $20 due so the postpaid MARC completes cleanly.
	payHybrid2, err := a.alpha.Payments().Create(ctx, billing.RecordExternalPaymentParams{
		InvoiceID:     m2Hybrid.ID,
		Amount:        decUSD(20_000_000),
		TransactionID: "s260-m2-hybrid-wire",
	})
	require.NoError(t, err)
	require.Equal(t, billing.PaymentSucceeded, payHybrid2.Status)

	marc, err = a.alpha.Commits().Get(ctx, marc.ID)
	require.NoError(t, err)
	require.Equal(t, billing.CommitStatusCompleted, marc.Status)
	require.Equal(t, billing.CommitInstallmentCompleted, marc.Installments[1].Status)

	booksAudited(t, a.world)
}

func closedPeriodBackfillRefusesPartialDetail(t *testing.T) {
	w := newWorld(t, calendarMonths)
	ctx := t.Context()
	earlyInMonth(w)
	start := w.clock.Now().UTC()
	end := time.Date(start.Year(), start.Month()+1, 1, 0, 0, 0, 0, time.UTC)

	usageMeter(t, w.alpha, 1_000_000)
	customer := billing.CustomerID(uuid.New())
	require.NoError(t, w.alpha.Customers().Ensure(ctx, []billing.CustomerID{customer}))

	early := usageInput(customer, "early-90", 90)
	early.Timestamp = start
	require.Empty(t, createEvents(t, w.alpha, early).Refused)
	w.clock.advanceTo(end.Add(-time.Hour))
	late := usageInput(customer, "late-10", 10)
	late.Timestamp = w.clock.Now().UTC()
	require.Empty(t, createEvents(t, w.alpha, late).Refused)

	fleet := quietFleet(t, w)
	nextMonth(w)
	postDays(t, fleet)
	invoices := periodUsageInvoices(t, w.alpha, customer)
	require.Len(t, invoices, 1)
	invoice := invoices[0]
	require.Equal(t, decUSD(100_000_000), invoice.Total)

	params := billing.CreateUsageBackfillParams{
		Reason:           "check the billed usage against retained detail",
		ClosedPeriodMode: billing.UsageBackfillClosedPeriodPreview,
		WindowFrom:       &invoice.Usage.PeriodStartsAt,
		WindowTo:         &invoice.Usage.PeriodEndsAt,
		CustomerIDs:      []billing.CustomerID{customer},
	}
	full, err := w.alpha.Usage().CreateBackfill(ctx, params)
	require.NoError(t, err)
	require.Len(t, full.Diffs, 1)
	require.Equal(t, billing.UsageBackfillDiffNone, full.Diffs[0].Resolution)
	require.Equal(t, invoice.Total, full.Diffs[0].ExpectedAmount)

	ageUsage(t, w, "1", 10*time.Minute)
	rollUp(t, w)

	storeExec(t, w, "ALTER TABLE {db}.usage_events DELETE WHERE merchant_id = {m} AND id = 'early-90' SETTINGS mutations_sync = 2")
	partial, err := w.alpha.Usage().CreateBackfill(ctx, params)
	require.NoError(t, err)
	require.Len(t, partial.Diffs, 1)
	diff := partial.Diffs[0]
	require.Equal(t, invoice.ID, diff.TargetInvoiceID)
	require.Equal(t, invoice.Total, diff.BilledAmount)
	require.Equal(t, decUSD(0), diff.DiffAmount, "partial detail proposed %s with resolution %s", diff.DiffAmount, diff.Resolution)
	require.Equal(t, billing.UsageBackfillDiffInsufficientDetail, diff.Resolution)
	require.Empty(t, diff.Lines)
	require.NotNil(t, partial.DiffDigest)
	applied, err := w.alpha.Usage().ApplyBackfill(ctx, partial.ID, billing.ApplyUsageBackfillParams{
		ExpectedDiffDigest: *partial.DiffDigest,
	}, openrails.WithIdempotencyKey("confirm-partial-detail"))
	require.NoError(t, err)
	require.Len(t, applied.Diffs, 1)
	require.Nil(t, applied.Diffs[0].AppliedAt)
	require.Nil(t, applied.Diffs[0].CreditNoteID)
	require.Nil(t, applied.Diffs[0].AdjustmentInvoiceID)
	require.Empty(t, collect(t, w.alpha.CreditNotes().List(ctx, billing.CreditNoteListParams{InvoiceID: invoice.ID})))

	storeExec(t, w, "ALTER TABLE {db}.usage_events DELETE WHERE merchant_id = {m} AND id = 'late-10' SETTINGS mutations_sync = 2")
	rolledUp, err := w.alpha.Usage().CreateBackfill(ctx, params)
	require.NoError(t, err)
	require.Len(t, rolledUp.Diffs, 1)
	require.Equal(t, billing.UsageBackfillDiffNone, rolledUp.Diffs[0].Resolution)
	require.Equal(t, invoice.Total, rolledUp.Diffs[0].ExpectedAmount)
}

func mixedBackfillPreview(t *testing.T) {
	t.Run("discard", func(t *testing.T) { exerciseMixedBackfillPreview(t, false) })
	t.Run("confirm", func(t *testing.T) { exerciseMixedBackfillPreview(t, true) })
	t.Run("confirm-after-customer-erasure", confirmMixedBackfillAfterErasure)
}

func exerciseMixedBackfillPreview(t *testing.T, confirm bool) {
	w := newWorld(t, calendarMonths)
	ctx := t.Context()
	earlyInMonth(w)
	usageMeter(t, w.alpha, 1_000_000)
	customer := billing.CustomerID(uuid.New())
	require.NoError(t, w.alpha.Customers().Ensure(ctx, []billing.CustomerID{customer}))

	original := usageInput(customer, "mixed-original", 50)
	original.Timestamp = w.clock.Now().UTC()
	require.Empty(t, createEvents(t, w.alpha, original).Refused)
	fleet := quietFleet(t, w)
	nextMonth(w)
	postDays(t, fleet)
	require.Len(t, periodUsageInvoices(t, w.alpha, customer), 1)

	closed := usageInput(customer, "mixed-closed", 30)
	closed.Timestamp = original.Timestamp.Add(time.Hour)
	open := usageInput(customer, "mixed-open", 10)
	open.Timestamp = w.clock.Now().UTC()
	preview, err := w.alpha.Usage().CreateBackfill(ctx, billing.CreateUsageBackfillParams{
		Reason:           "late usage across a billing boundary",
		ClosedPeriodMode: billing.UsageBackfillClosedPeriodPreview,
		Events:           []billing.UsageEvent{open, closed},
	})
	require.NoError(t, err)
	require.Equal(t, billing.UsageBackfillPendingConfirmation, preview.Status)
	require.Equal(t, 2, preview.AcceptedCount)
	require.Len(t, preview.Diffs, 1)
	require.Equal(t, decUSD(30_000_000), preview.Diffs[0].DiffAmount)
	before := billedUsage{Requests: 1, Quantity: qty("50"), PeriodQuantity: qty("50")}
	assert.Equal(t, before, readUsage(t, w, w.alpha.MerchantID()), "preview must leave usage untouched")
	rawCount := "SELECT count() FROM {db}.usage_events WHERE merchant_id = {m}"
	assert.EqualValues(t, 1, storeCount(t, w, rawCount), "preview must store neither event")

	if confirm {
		require.NotNil(t, preview.DiffDigest)
		applied, err := w.alpha.Usage().ApplyBackfill(ctx, preview.ID, billing.ApplyUsageBackfillParams{
			ExpectedDiffDigest: *preview.DiffDigest,
		}, openrails.WithIdempotencyKey("mixed-confirm"))
		require.NoError(t, err)
		require.Equal(t, billing.UsageBackfillCompleted, applied.Status)
		require.NotNil(t, applied.Diffs[0].AdjustmentInvoiceID)
		adjustment, err := w.alpha.Invoices().Get(ctx, *applied.Diffs[0].AdjustmentInvoiceID)
		require.NoError(t, err)
		require.Equal(t, decUSD(30_000_000), adjustment.Total)
		require.Equal(t, billedUsage{Requests: 3, Quantity: qty("90"), PeriodQuantity: qty("90")}, readUsage(t, w, w.alpha.MerchantID()))
	} else {
		discarded, err := w.alpha.Usage().DiscardBackfill(ctx, preview.ID, billing.DiscardUsageBackfillParams{})
		require.NoError(t, err)
		require.Equal(t, billing.UsageBackfillDiscarded, discarded.Status)
		assert.Equal(t, before, readUsage(t, w, w.alpha.MerchantID()), "discard must leave usage untouched")
		assert.EqualValues(t, 1, storeCount(t, w, rawCount), "discard must store neither event")
		adjustments, err := invoke[*billing.ListPage[billing.Invoice]](ctx, w.alpha, "ListInvoices", billing.InvoiceListParams{
			CustomerID: customer, Origin: billing.InvoiceOriginMerchant,
		})
		require.NoError(t, err)
		require.Empty(t, adjustments.Items)
	}

	nextMonth(w)
	postDays(t, fleet)
	invoices := periodUsageInvoices(t, w.alpha, customer)
	if confirm {
		require.Len(t, invoices, 2)
		require.Equal(t, decUSD(10_000_000), invoices[1].Total)
	} else {
		require.Len(t, invoices, 1)
	}
}

func confirmMixedBackfillAfterErasure(t *testing.T) {
	w := newWorld(t, calendarMonths)
	ctx := t.Context()
	earlyInMonth(w)
	usageMeter(t, w.alpha, 1_000_000)
	erased, remaining := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
	require.NoError(t, w.alpha.Customers().Ensure(ctx, []billing.CustomerID{erased, remaining}))

	original := usageInput(remaining, "erasure-original", 50)
	original.Timestamp = w.clock.Now().UTC()
	require.Empty(t, createEvents(t, w.alpha, original).Refused)
	fleet := quietFleet(t, w)
	nextMonth(w)
	postDays(t, fleet)

	closed := usageInput(remaining, "erasure-closed", 30)
	closed.Timestamp = original.Timestamp.Add(time.Hour)
	keep := usageInput(remaining, "erasure-keep", 10)
	keep.Timestamp = w.clock.Now().UTC()
	drop := usageInput(erased, "erasure-drop", 20)
	drop.Timestamp = keep.Timestamp
	preview, err := w.alpha.Usage().CreateBackfill(ctx, billing.CreateUsageBackfillParams{
		Reason:           "late usage for two customers",
		ClosedPeriodMode: billing.UsageBackfillClosedPeriodPreview,
		Events:           []billing.UsageEvent{closed, keep, drop},
	})
	require.NoError(t, err)
	require.Equal(t, billing.UsageBackfillPendingConfirmation, preview.Status)
	require.Equal(t, 2, preview.OpenEventCount)
	require.Len(t, preview.Diffs, 1)
	require.NotNil(t, preview.DiffDigest)

	receipt, err := w.alpha.Customers().Delete(ctx, erased)
	require.NoError(t, err)
	require.Equal(t, billing.CustomerErasureCommitted, receipt.State)
	pending, err := w.alpha.Usage().GetBackfill(ctx, preview.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, pending.OpenEventCount)

	applied, err := w.alpha.Usage().ApplyBackfill(ctx, preview.ID, billing.ApplyUsageBackfillParams{
		ExpectedDiffDigest: *preview.DiffDigest,
	}, openrails.WithIdempotencyKey("mixed-confirm-after-erasure"))
	require.NoError(t, err)
	require.Equal(t, billing.UsageBackfillCompleted, applied.Status)
	const rawEvents = "SELECT count() FROM {db}.usage_events WHERE merchant_id = {m}"
	assert.Zero(t, storeCount(t, w, rawEvents+" AND id = 'erasure-drop'"))
	assert.EqualValues(t, 1, storeCount(t, w, rawEvents+" AND id = 'erasure-keep'"))

	nextMonth(w)
	postDays(t, fleet)
	assert.Empty(t, periodUsageInvoices(t, w.alpha, erased))
	invoices := periodUsageInvoices(t, w.alpha, remaining)
	require.Len(t, invoices, 2)
	assert.Equal(t, decUSD(10_000_000), invoices[1].Total)
}
