package reconcile

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/modules/invoices/observed"
)

func TestSelectAndResolveScheduleAttemptsUnverified(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	anchor := now.Add(20 * 24 * time.Hour)
	cycle1 := anchor.Add(-720 * time.Hour) // now - 10d
	cycle2 := anchor.Add(-2 * 720 * time.Hour)

	histInv := uuid.New()
	histPay := uuid.New()
	cycleInv := uuid.New()
	initialInv := uuid.New()
	unknownInv := uuid.New()
	adjInv := uuid.New()

	txns := []RemoteTransaction{
		// Initial signup charge (no placed/historical renewal link): must be dropped.
		{TransactionID: "init_unplaced", Type: TransactionTypeSale, Success: true, OccurredAt: now.Add(-180 * 24 * time.Hour)},
		// Placed bill whose Kind is initial/unknown/adjustment: must be dropped.
		{TransactionID: "init_placed", Type: TransactionTypeSale, Success: true, OccurredAt: now.Add(-180 * 24 * time.Hour),
			PlacedInvoice: &initialInv, ObservedBill: &observed.Bill{Kind: "initial", PeriodStart: now.Add(-180 * 24 * time.Hour)}},
		{TransactionID: "unk_placed", Type: TransactionTypeSale, Success: true, OccurredAt: now.Add(-180 * 24 * time.Hour),
			PlacedInvoice: &unknownInv, ObservedBill: &observed.Bill{Kind: observed.KindUnknown, PeriodStart: now.Add(-180 * 24 * time.Hour)}},
		{TransactionID: "adj_placed", Type: TransactionTypeSale, Success: true, OccurredAt: now.Add(-15 * 24 * time.Hour),
			PlacedInvoice: &adjInv, ObservedBill: &observed.Bill{Kind: "adjustment", PeriodStart: now.Add(-15 * 24 * time.Hour)}},
		// Refund is not a charge attempt: must be dropped.
		{TransactionID: "ref_1", Type: TransactionTypeRefund, Success: true, OccurredAt: now.Add(-5 * 24 * time.Hour)},
		// Historical approved renewal from BackfillSubscriptionPayments: must be admitted.
		{TransactionID: "hist_ok", Type: TransactionTypeSale, Success: true, OccurredAt: cycle1.Add(3 * 24 * time.Hour),
			HistoricalRenewalInvoice: &histInv, HistoricalRenewalPayment: &histPay},
		// Decline on same cycle: must be admitted and map to identical renewal_due_at.
		{TransactionID: "hist_decl", Type: TransactionTypeSale, Success: false, OccurredAt: cycle1.Add(2 * time.Hour)},
		// Placed cycle renewal: must be admitted even without hasPeriodEnd.
		{TransactionID: "cycle_ok", Type: TransactionTypeSale, Success: true, OccurredAt: cycle2.Add(time.Hour),
			PlacedInvoice: &cycleInv, ObservedBill: &observed.Bill{Kind: "renewal", PeriodStart: cycle2, PeriodEnd: cycle1}},
	}

	got, needAnchor := selectScheduleAttempts(txns, false, time.Time{})
	require.True(t, needAnchor)
	ids := make([]string, len(got))
	for i, c := range got {
		ids[i] = c.TransactionID
	}
	require.Equal(t, []string{"hist_ok", "hist_decl", "cycle_ok"}, ids)

	// Decline and approved retry on cycle1 resolve to the exact same renewal_due_at.
	dueOK, invOK, payOK, placedOK, histOK := resolveAttemptRenewal(got[0], false, time.Time{}, anchor, 720, 0)
	require.False(t, placedOK)
	require.True(t, histOK)
	require.True(t, dueOK.Equal(cycle1), "approved historical retry due=%s want=%s", dueOK, cycle1)
	require.NotNil(t, invOK)
	require.Equal(t, histInv, *invOK)
	require.NotNil(t, payOK)
	require.Equal(t, histPay, *payOK)

	dueDecl, invDecl, payDecl, placedDecl, histDecl := resolveAttemptRenewal(got[1], false, time.Time{}, anchor, 720, 0)
	require.False(t, placedDecl)
	require.False(t, histDecl)
	require.True(t, dueDecl.Equal(cycle1), "declined attempt due=%s want=%s", dueDecl, cycle1)
	require.Nil(t, invDecl)
	require.Nil(t, payDecl)

	// Placed cycle renewal uses ObservedBill.PeriodStart and PlacedInvoice.
	dueCycle, invCycle, payCycle, placedCycle, histCycle := resolveAttemptRenewal(got[2], false, time.Time{}, anchor, 720, 0)
	require.True(t, placedCycle)
	require.False(t, histCycle)
	require.True(t, dueCycle.Equal(cycle2))
	require.NotNil(t, invCycle)
	require.Equal(t, cycleInv, *invCycle)
	require.Nil(t, payCycle)
}

func TestSelectAndResolveScheduleAttemptsVerifiedPreCutoff(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	due := now.Add(20 * 24 * time.Hour)
	cutoff := due.Add(-AlignmentSlack(nil, nil))
	olderCycle := due.Add(-3 * 720 * time.Hour) // ~70 days before now (Phase 2b)
	placedCycleStart := due.Add(-720 * time.Hour)

	histInv := uuid.New()
	histPay := uuid.New()
	placedInv := uuid.New()

	txns := []RemoteTransaction{
		// Unplaced pre-cutoff approved sale (e.g. initial): must be dropped.
		{TransactionID: "pre_unplaced_ok", Type: TransactionTypeSale, Success: true, OccurredAt: olderCycle},
		// Unplaced pre-cutoff decline without HistoricalRenewalDecline: must be dropped.
		{TransactionID: "pre_unplaced_decl", Type: TransactionTypeSale, Success: false, OccurredAt: olderCycle},
		// Historical approved renewal in Phase 2b (before cutoff): must be admitted.
		{TransactionID: "phase2b_ok", Type: TransactionTypeSale, Success: true, OccurredAt: olderCycle.Add(4 * time.Hour),
			HistoricalRenewalInvoice: &histInv, HistoricalRenewalPayment: &histPay},
		// Historical renewal decline in Phase 2b (before cutoff): must be admitted.
		{TransactionID: "phase2b_decl", Type: TransactionTypeSale, Success: false, OccurredAt: olderCycle.Add(time.Hour),
			HistoricalRenewalDecline: true},
		// Placed cycle renewal before cutoff: must be admitted.
		{TransactionID: "pre_placed_cycle", Type: TransactionTypeSale, Success: true, OccurredAt: placedCycleStart,
			PlacedInvoice: &placedInv, ObservedBill: &observed.Bill{Kind: "renewal", PeriodStart: placedCycleStart, PeriodEnd: due}},
		// Live renewal at/after cutoff: must be admitted and resolve to due.
		{TransactionID: "live_due", Type: TransactionTypeSale, Success: true, OccurredAt: due},
	}

	got, needAnchor := selectScheduleAttempts(txns, true, cutoff)
	require.True(t, needAnchor)
	ids := make([]string, len(got))
	for i, c := range got {
		ids[i] = c.TransactionID
	}
	require.Equal(t, []string{"phase2b_ok", "phase2b_decl", "pre_placed_cycle", "live_due"}, ids)

	dueOK, invOK, payOK, _, histOK := resolveAttemptRenewal(got[0], true, due, due, 720, 0)
	require.True(t, histOK)
	require.True(t, dueOK.Equal(olderCycle))
	require.Equal(t, histInv, *invOK)
	require.Equal(t, histPay, *payOK)

	dueDecl, invDecl, _, _, histDecl := resolveAttemptRenewal(got[1], true, due, due, 720, 0)
	require.True(t, histDecl)
	require.True(t, dueDecl.Equal(olderCycle), "Phase 2b decline and approval share exact renewal_due_at")
	require.Nil(t, invDecl)

	duePlaced, invPlaced, _, placedFlag, _ := resolveAttemptRenewal(got[2], true, due, due, 720, 0)
	require.True(t, placedFlag)
	require.True(t, duePlaced.Equal(placedCycleStart))
	require.Equal(t, placedInv, *invPlaced)

	dueLive, _, _, placedLive, histLive := resolveAttemptRenewal(got[3], true, due, due, 720, 0)
	require.False(t, placedLive)
	require.False(t, histLive)
	require.True(t, dueLive.Equal(due))
}

func TestSelectScheduleAttemptsDropsPlacedNonRenewalsAfterCutoff(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	due := now.Add(20 * 24 * time.Hour)
	cutoff := due.Add(-AlignmentSlack(nil, nil))
	initInv, unkInv, adjInv := uuid.New(), uuid.New(), uuid.New()

	txns := []RemoteTransaction{
		{TransactionID: "init_after_cutoff", Type: TransactionTypeSale, Success: true, OccurredAt: due,
			PlacedInvoice: &initInv, ObservedBill: &observed.Bill{Kind: "initial", PeriodStart: due}},
		{TransactionID: "unk_after_cutoff", Type: TransactionTypeSale, Success: true, OccurredAt: due,
			PlacedInvoice: &unkInv, ObservedBill: &observed.Bill{Kind: observed.KindUnknown, PeriodStart: due}},
		{TransactionID: "adj_after_cutoff", Type: TransactionTypeSale, Success: true, OccurredAt: due,
			PlacedInvoice: &adjInv, ObservedBill: &observed.Bill{Kind: "adjustment", PeriodStart: due}},
		{TransactionID: "live_rebill", Type: TransactionTypeSale, Success: true, OccurredAt: due},
	}

	got, _ := selectScheduleAttempts(txns, true, cutoff)
	require.Len(t, got, 1)
	require.Equal(t, "live_rebill", got[0].TransactionID)
}

func TestResolveAttemptRenewalEndedSubAnchorsAndFallbacks(t *testing.T) {
	started := time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)
	cycle2 := started.Add(2 * 720 * time.Hour) // 60 days after start
	histInv, histPay := uuid.New(), uuid.New()

	// Ended subscription without subscription_terms anchors retries onto StartedAt + cadence.
	decl := RemoteTransaction{TransactionID: "end_decl", Type: TransactionTypeSale, Success: false, OccurredAt: cycle2.Add(2 * time.Hour), HistoricalRenewalDecline: true}
	okRetry := RemoteTransaction{TransactionID: "end_ok", Type: TransactionTypeSale, Success: true, OccurredAt: cycle2.Add(48 * time.Hour),
		HistoricalRenewalInvoice: &histInv, HistoricalRenewalPayment: &histPay}

	got, needAnchor := selectScheduleAttempts([]RemoteTransaction{decl, okRetry}, false, time.Time{})
	require.True(t, needAnchor)
	require.Len(t, got, 2)

	dueDecl, _, _, _, histDecl := resolveAttemptRenewal(got[0], false, time.Time{}, started, 720, 0)
	dueOK, invOK, payOK, _, histOK := resolveAttemptRenewal(got[1], false, time.Time{}, started, 720, 0)
	require.True(t, histDecl)
	require.True(t, histOK)
	require.True(t, dueDecl.Equal(cycle2), "ended-sub decline due=%s want=%s", dueDecl, cycle2)
	require.True(t, dueOK.Equal(cycle2), "ended-sub approval due=%s want=%s", dueOK, cycle2)
	require.NotNil(t, invOK)
	require.Equal(t, histInv, *invOK)
	require.NotNil(t, payOK)
	require.Equal(t, histPay, *payOK)

	// Without any anchor or cadence, fallback uses the attempt's own timestamp.
	dueFallback, _, _, _, _ := resolveAttemptRenewal(got[1], false, time.Time{}, time.Time{}, 0, 0)
	require.True(t, dueFallback.Equal(okRetry.OccurredAt))
}

func TestCycleDueForAttemptDailyPlanAcrossRetention(t *testing.T) {
	anchor := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	want := anchor.AddDate(0, 0, -400)
	got := cycleDueForAttempt(anchor, want.Add(2*time.Hour), 24, 0)
	require.True(t, got.Equal(want), "daily cycle 400 days back=%s want=%s", got, want)
}

func TestSelectAndResolveScheduleAttemptsSymmetryAndPaymentLink(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	anchor := now.Add(-30 * 24 * time.Hour)
	placedInv := uuid.New()
	placedPay := uuid.New()
	existingPay := uuid.New()

	txns := []RemoteTransaction{
		// Placed cycle renewal with HistoricalRenewalPayment links payment_id.
		{TransactionID: "placed_with_pay", Type: TransactionTypeSale, Success: true, OccurredAt: anchor.Add(time.Hour),
			PlacedInvoice: &placedInv, HistoricalRenewalPayment: &placedPay,
			ObservedBill: &observed.Bill{Kind: "renewal", PeriodStart: anchor, PeriodEnd: now}},
		// Already-recorded historical renewal (payment without invoice) must still be admitted.
		{TransactionID: "existing_pay_only", Type: TransactionTypeSale, Success: true, OccurredAt: anchor.Add(2 * time.Hour),
			HistoricalRenewalPayment: &existingPay},
		// Observed renewal bill without PlacedInvoice (e.g. SourceUnpricedRenewal) must not be dropped.
		{TransactionID: "unpriced_renewal", Type: TransactionTypeSale, Success: true, OccurredAt: anchor.Add(3 * time.Hour),
			ObservedBill: &observed.Bill{Kind: "renewal", PeriodStart: anchor, PeriodEnd: now}},
		// Decline on same ended subscription.
		{TransactionID: "ended_decline", Type: TransactionTypeSale, Success: false, OccurredAt: anchor.Add(4 * time.Hour)},
	}

	got, needAnchor := selectScheduleAttempts(txns, false, time.Time{})
	require.True(t, needAnchor)
	ids := make([]string, len(got))
	for i, c := range got {
		ids[i] = c.TransactionID
	}
	require.Equal(t, []string{"placed_with_pay", "existing_pay_only", "unpriced_renewal", "ended_decline"}, ids)

	_, inv0, pay0, placed0, _ := resolveAttemptRenewal(got[0], false, time.Time{}, anchor, 720, 0)
	require.True(t, placed0)
	require.NotNil(t, inv0)
	require.Equal(t, placedInv, *inv0)
	require.NotNil(t, pay0)
	require.Equal(t, placedPay, *pay0)

	_, inv1, pay1, _, hist1 := resolveAttemptRenewal(got[1], false, time.Time{}, anchor, 720, 0)
	require.True(t, hist1)
	require.Nil(t, inv1)
	require.NotNil(t, pay1)
	require.Equal(t, existingPay, *pay1)

	_, _, _, _, hist2 := resolveAttemptRenewal(got[2], false, time.Time{}, anchor, 720, 0)
	require.True(t, hist2)
}
