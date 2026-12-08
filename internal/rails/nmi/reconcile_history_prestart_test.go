package nmi

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/internal/db/gen"
	nmiint "github.com/open-rails/openrails/internal/integrations/nmi"
	"github.com/open-rails/openrails/internal/reconcile"
)

func testNMIQuerySale(id, vault, amount, currency string, at time.Time, approved bool) nmiint.QueryTransaction {
	success := "1"
	cond := "complete"
	if !approved {
		success = "0"
		cond = "failed"
	}
	return nmiint.QueryTransaction{
		TransactionID:   id,
		Condition:       cond,
		Currency:        currency,
		CustomerVaultID: vault,
		Actions: []nmiint.QueryAction{
			{Amount: amount, ActionType: "sale", Date: at.UTC().Format(nmiint.QueryTimeFormat), Success: success, Source: "api"},
		},
	}
}

func makeCharge(t *testing.T, raw nmiint.QueryTransaction, customer uuid.UUID, preStart []gen.ListCustomerPSPSubscriptionsRow) *nmiCharge {
	t.Helper()
	require.NoError(t, qualifyNMITransaction(raw))
	txns := normalizeNMITransaction(raw)
	require.NotEmpty(t, txns)
	return &nmiCharge{raw: raw, txns: txns, customer: customer, preStart: preStart}
}

func ptrStr(s string) *string        { return &s }
func ptrInt64(v int64) *int64        { return &v }
func ptrInt32(v int32) *int32        { return &v }
func ptrTime(v time.Time) *time.Time { return &v }

func TestIsPreStart(t *testing.T) {
	start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	sub := gen.ListCustomerPSPSubscriptionsRow{
		ID:                 uuid.New(),
		RailSubscriptionID: ptrStr("sched_1"),
		StartedAt:          ptrTime(start),
	}

	require.True(t, isPreStart(sub, start.Add(-30*24*time.Hour)))
	require.True(t, isPreStart(sub, start.Add(-reconcile.BoundarySlack-time.Second)))
	require.False(t, isPreStart(sub, start.Add(-reconcile.BoundarySlack)))
	require.False(t, isPreStart(sub, start))
	require.False(t, isPreStart(sub, time.Time{}))

	noSched := sub
	noSched.RailSubscriptionID = nil
	require.False(t, isPreStart(noSched, start.Add(-30*24*time.Hour)))

	noStart := sub
	noStart.StartedAt = nil
	require.False(t, isPreStart(noStart, start.Add(-30*24*time.Hour)))
}

func TestPlaceDay0StandaloneSales(t *testing.T) {
	day := 24 * time.Hour
	customer := uuid.New()
	scheduleStart := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)

	t.Run("unique_30d_day0_sale_matches_and_marks_metadata", func(t *testing.T) {
		subID := uuid.New()
		sub := gen.ListCustomerPSPSubscriptionsRow{
			ID:                 subID,
			CustomerID:         customer,
			RailSubscriptionID: ptrStr("sched_day0"),
			StartedAt:          ptrTime(scheduleStart),
			TermsAmount:        ptrInt64(23_000_000),
			TermsCurrency:      ptrStr("USD"),
			TermsCadenceHours:  ptrInt32(720),
		}
		day0At := scheduleStart.Add(-30 * day)
		c := makeCharge(t, testNMIQuerySale("tx_day0", "v1", "23.00", "USD", day0At, true), customer, []gen.ListCustomerPSPSubscriptionsRow{sub})
		byID := map[string]*nmiCharge{"tx_day0": c}

		placeDay0StandaloneSales(byID, []string{"tx_day0"}, []*nmiCharge{c})
		require.Equal(t, subID, c.sub)
		require.Equal(t, nmiAttributionDay0Sale, c.txns[0].PaymentMetadata[nmiAttributionMetaKey])
	})

	t.Run("price_fallback_calendar_month_with_slack", func(t *testing.T) {
		subID := uuid.New()
		mar31 := time.Date(2026, 3, 31, 0, 0, 0, 0, time.UTC)
		sub := gen.ListCustomerPSPSubscriptionsRow{
			ID:                 subID,
			CustomerID:         customer,
			RailSubscriptionID: ptrStr("sched_cal"),
			StartedAt:          ptrTime(mar31),
			PriceAmount:        ptrInt64(19_990_000),
			PriceCurrency:      ptrStr("USD"),
			PriceCadenceMonths: ptrInt32(1),
		}
		// Feb 28 (calendar month prior) minus 2 days within 5-day slack.
		day0At := time.Date(2026, 2, 26, 12, 0, 0, 0, time.UTC)
		c := makeCharge(t, testNMIQuerySale("tx_cal", "v1", "19.99", "USD", day0At, true), customer, []gen.ListCustomerPSPSubscriptionsRow{sub})
		byID := map[string]*nmiCharge{"tx_cal": c}

		placeDay0StandaloneSales(byID, []string{"tx_cal"}, []*nmiCharge{c})
		require.Equal(t, subID, c.sub)
	})

	t.Run("mismatched_amount_stays_unplaced", func(t *testing.T) {
		sub := gen.ListCustomerPSPSubscriptionsRow{
			ID:                 uuid.New(),
			CustomerID:         customer,
			RailSubscriptionID: ptrStr("sched_amt"),
			StartedAt:          ptrTime(scheduleStart),
			TermsAmount:        ptrInt64(23_000_000),
			TermsCurrency:      ptrStr("USD"),
			TermsCadenceHours:  ptrInt32(720),
		}
		c := makeCharge(t, testNMIQuerySale("tx_wrong_amt", "v1", "19.00", "USD", scheduleStart.Add(-30*day), true), customer, []gen.ListCustomerPSPSubscriptionsRow{sub})
		byID := map[string]*nmiCharge{"tx_wrong_amt": c}

		placeDay0StandaloneSales(byID, []string{"tx_wrong_amt"}, []*nmiCharge{c})
		require.Equal(t, uuid.Nil, c.sub)
	})

	t.Run("mismatched_currency_stays_unplaced", func(t *testing.T) {
		sub := gen.ListCustomerPSPSubscriptionsRow{
			ID:                 uuid.New(),
			CustomerID:         customer,
			RailSubscriptionID: ptrStr("sched_cur"),
			StartedAt:          ptrTime(scheduleStart),
			TermsAmount:        ptrInt64(23_000_000),
			TermsCurrency:      ptrStr("USD"),
			TermsCadenceHours:  ptrInt32(720),
		}
		c := makeCharge(t, testNMIQuerySale("tx_eur", "v1", "23.00", "EUR", scheduleStart.Add(-30*day), true), customer, []gen.ListCustomerPSPSubscriptionsRow{sub})
		byID := map[string]*nmiCharge{"tx_eur": c}

		placeDay0StandaloneSales(byID, []string{"tx_eur"}, []*nmiCharge{c})
		require.Equal(t, uuid.Nil, c.sub)
	})

	t.Run("multiple_matching_subscriptions_stays_unplaced", func(t *testing.T) {
		sub1 := gen.ListCustomerPSPSubscriptionsRow{
			ID:                 uuid.New(),
			CustomerID:         customer,
			RailSubscriptionID: ptrStr("sched_a"),
			StartedAt:          ptrTime(scheduleStart),
			TermsAmount:        ptrInt64(23_000_000),
			TermsCurrency:      ptrStr("USD"),
			TermsCadenceHours:  ptrInt32(720),
		}
		sub2 := gen.ListCustomerPSPSubscriptionsRow{
			ID:                 uuid.New(),
			CustomerID:         customer,
			RailSubscriptionID: ptrStr("sched_b"),
			StartedAt:          ptrTime(scheduleStart.Add(2 * day)),
			TermsAmount:        ptrInt64(23_000_000),
			TermsCurrency:      ptrStr("USD"),
			TermsCadenceHours:  ptrInt32(720),
		}
		c := makeCharge(t, testNMIQuerySale("tx_ambig", "v1", "23.00", "USD", scheduleStart.Add(-30*day), true), customer, []gen.ListCustomerPSPSubscriptionsRow{sub1, sub2})
		byID := map[string]*nmiCharge{"tx_ambig": c}

		placeDay0StandaloneSales(byID, []string{"tx_ambig"}, []*nmiCharge{c})
		require.Equal(t, uuid.Nil, c.sub)
	})

	t.Run("two_standalone_sales_competing_for_one_subscription_stay_unplaced", func(t *testing.T) {
		sub := gen.ListCustomerPSPSubscriptionsRow{
			ID:                 uuid.New(),
			CustomerID:         customer,
			RailSubscriptionID: ptrStr("sched_one"),
			StartedAt:          ptrTime(scheduleStart),
			TermsAmount:        ptrInt64(23_000_000),
			TermsCurrency:      ptrStr("USD"),
			TermsCadenceHours:  ptrInt32(720),
		}
		c1 := makeCharge(t, testNMIQuerySale("tx_1", "v1", "23.00", "USD", scheduleStart.Add(-30*day), true), customer, []gen.ListCustomerPSPSubscriptionsRow{sub})
		c2 := makeCharge(t, testNMIQuerySale("tx_2", "v1", "23.00", "USD", scheduleStart.Add(-28*day), true), customer, []gen.ListCustomerPSPSubscriptionsRow{sub})
		byID := map[string]*nmiCharge{"tx_1": c1, "tx_2": c2}

		placeDay0StandaloneSales(byID, []string{"tx_1", "tx_2"}, []*nmiCharge{c1, c2})
		require.Equal(t, uuid.Nil, c1.sub)
		require.Equal(t, uuid.Nil, c2.sub)
	})

	t.Run("already_has_day0_sale_blocks_chaining_to_older_standalone", func(t *testing.T) {
		sub := gen.ListCustomerPSPSubscriptionsRow{
			ID:                 uuid.New(),
			CustomerID:         customer,
			RailSubscriptionID: ptrStr("sched_chained"),
			StartedAt:          ptrTime(scheduleStart),
			TermsAmount:        ptrInt64(23_000_000),
			TermsCurrency:      ptrStr("USD"),
			TermsCadenceHours:  ptrInt32(720),
			HasDay0Sale:        true,
		}
		c := makeCharge(t, testNMIQuerySale("tx_neg30", "v1", "23.00", "USD", scheduleStart.Add(-30*day), true), customer, []gen.ListCustomerPSPSubscriptionsRow{sub})
		byID := map[string]*nmiCharge{"tx_neg30": c}

		placeDay0StandaloneSales(byID, []string{"tx_neg30"}, []*nmiCharge{c})
		require.Equal(t, uuid.Nil, c.sub)
	})

	t.Run("already_has_prior_payment_blocks_day0_match", func(t *testing.T) {
		sub := gen.ListCustomerPSPSubscriptionsRow{
			ID:                 uuid.New(),
			CustomerID:         customer,
			RailSubscriptionID: ptrStr("sched_prior"),
			StartedAt:          ptrTime(scheduleStart),
			TermsAmount:        ptrInt64(23_000_000),
			TermsCurrency:      ptrStr("USD"),
			TermsCadenceHours:  ptrInt32(720),
			EarliestPaymentAt:  scheduleStart.Add(-29 * day),
		}
		c := makeCharge(t, testNMIQuerySale("tx_extra", "v1", "23.00", "USD", scheduleStart.Add(-30*day), true), customer, []gen.ListCustomerPSPSubscriptionsRow{sub})
		byID := map[string]*nmiCharge{"tx_extra": c}

		placeDay0StandaloneSales(byID, []string{"tx_extra"}, []*nmiCharge{c})
		require.Equal(t, uuid.Nil, c.sub)
	})

	t.Run("outside_one_cadence_plus_slack_stays_unplaced", func(t *testing.T) {
		sub := gen.ListCustomerPSPSubscriptionsRow{
			ID:                 uuid.New(),
			CustomerID:         customer,
			RailSubscriptionID: ptrStr("sched_old"),
			StartedAt:          ptrTime(scheduleStart),
			TermsAmount:        ptrInt64(23_000_000),
			TermsCurrency:      ptrStr("USD"),
			TermsCadenceHours:  ptrInt32(720),
		}
		// 40 days before start > 30d + 5d slack.
		c := makeCharge(t, testNMIQuerySale("tx_too_old", "v1", "23.00", "USD", scheduleStart.Add(-40*day), true), customer, []gen.ListCustomerPSPSubscriptionsRow{sub})
		byID := map[string]*nmiCharge{"tx_too_old": c}

		placeDay0StandaloneSales(byID, []string{"tx_too_old"}, []*nmiCharge{c})
		require.Equal(t, uuid.Nil, c.sub)
	})

	t.Run("declined_or_unknown_cadence_stays_unplaced", func(t *testing.T) {
		sub := gen.ListCustomerPSPSubscriptionsRow{
			ID:                 uuid.New(),
			CustomerID:         customer,
			RailSubscriptionID: ptrStr("sched_dec"),
			StartedAt:          ptrTime(scheduleStart),
			TermsAmount:        ptrInt64(23_000_000),
			TermsCurrency:      ptrStr("USD"),
			TermsCadenceHours:  ptrInt32(720),
		}
		declined := makeCharge(t, testNMIQuerySale("tx_dec", "v1", "23.00", "USD", scheduleStart.Add(-30*day), false), customer, []gen.ListCustomerPSPSubscriptionsRow{sub})
		placeDay0StandaloneSales(map[string]*nmiCharge{"tx_dec": declined}, []string{"tx_dec"}, []*nmiCharge{declined})
		require.Equal(t, uuid.Nil, declined.sub)

		noCadence := sub
		noCadence.TermsCadenceHours = nil
		sale := makeCharge(t, testNMIQuerySale("tx_nocad", "v1", "23.00", "USD", scheduleStart.Add(-30*day), true), customer, []gen.ListCustomerPSPSubscriptionsRow{noCadence})
		placeDay0StandaloneSales(map[string]*nmiCharge{"tx_nocad": sale}, []string{"tx_nocad"}, []*nmiCharge{sale})
		require.Equal(t, uuid.Nil, sale.sub)
	})

	t.Run("same_batch_tied_recurring_pulls_effective_start_for_day0_sale", func(t *testing.T) {
		subID := uuid.New()
		day60 := scheduleStart.Add(60 * day)
		day30 := scheduleStart.Add(30 * day)
		day0 := scheduleStart
		sub := gen.ListCustomerPSPSubscriptionsRow{
			ID:                 subID,
			CustomerID:         customer,
			RailSubscriptionID: ptrStr("sched_batch"),
			StartedAt:          ptrTime(day60),
			TermsAmount:        ptrInt64(23_000_000),
			TermsCurrency:      ptrStr("USD"),
			TermsCadenceHours:  ptrInt32(720),
		}
		// Day-30 recurring charge was already tied by tieByFilteredReport.
		tiedDay30 := makeCharge(t, testNMIQuerySale("tx_day30", "v1", "23.00", "USD", day30, true), customer, []gen.ListCustomerPSPSubscriptionsRow{sub})
		tiedDay30.sub = subID
		// Day-0 standalone sale is 60 days before stored StartedAt (day60),
		// but 30 days before the batch-tied day30 charge.
		day0Charge := makeCharge(t, testNMIQuerySale("tx_day0", "v1", "23.00", "USD", day0, true), customer, []gen.ListCustomerPSPSubscriptionsRow{sub})
		byID := map[string]*nmiCharge{"tx_day30": tiedDay30, "tx_day0": day0Charge}

		placeDay0StandaloneSales(byID, []string{"tx_day30", "tx_day0"}, []*nmiCharge{tiedDay30, day0Charge})
		require.Equal(t, subID, day0Charge.sub)
		require.Equal(t, nmiAttributionDay0Sale, day0Charge.txns[0].PaymentMetadata[nmiAttributionMetaKey])
	})
}

func TestEarliestRecordedApprovedSaleAt(t *testing.T) {
	now := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	d0 := now.Add(-60 * day)
	d30 := now.Add(-30 * day)

	txns := []reconcile.RemoteTransaction{
		{TransactionID: "tx_decline", Type: reconcile.TransactionTypeDecline, Success: false, OccurredAt: d0.Add(-5 * day)},
		{TransactionID: "tx_30", Type: reconcile.TransactionTypeSale, Success: true, OccurredAt: d30},
		{TransactionID: "tx_0", Type: reconcile.TransactionTypeSale, Success: true, OccurredAt: d0},
	}

	got, ok := earliestRecordedApprovedSaleAt(txns, nil, now, reconcile.HistoryLookback)
	require.True(t, ok)
	require.True(t, got.Equal(d0), "got %s want %s", got, d0)

	// If the earliest sale itself failed as unresolved, do not pull start back to it.
	got, ok = earliestRecordedApprovedSaleAt(txns, &reconcile.UnresolvedReceiptError{TransactionID: "tx_0", Err: errors.New("boom")}, now, reconcile.HistoryLookback)
	require.False(t, ok)
	require.True(t, got.IsZero())

	// If a later sale failed after tx_0 already succeeded, tx_0 still counts.
	got, ok = earliestRecordedApprovedSaleAt(txns, &reconcile.UnresolvedReceiptError{TransactionID: "tx_30", Err: errors.New("boom")}, now, reconcile.HistoryLookback)
	require.True(t, ok)
	require.True(t, got.Equal(d0), "got %s want %s", got, d0)
}
