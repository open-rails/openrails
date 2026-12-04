//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/modules/usagestreams"
)

// Failed usage is charged at posting from its grace windows in the event
// store: a window charges what it holds beyond its grace, less what the
// shorter windows starting in it charged, less what postings charged of it
// (one position a window). Intake charges nothing, so a resend, a replayed
// posting or a restore never charges a window twice, and pending money
// counts what is not posted yet. No wallet holds dollars: what a posting
// charges is owed on the customer's receivable.

// failure is a customer's failed compute event costing amount.
func failure(customer billing.CustomerID, id string, amount int64) billing.UsageEvent {
	e := usageInput(customer, id, 0)
	e.Outcome, e.Amount = billing.UsageFailed, ptr(amount)
	return e
}

// failedCharged is what the customer's usage invoices charged of failed
// usage: their failed-usage lines.
func failedCharged(t *testing.T, w *world, customer billing.CustomerID) int64 {
	t.Helper()
	var amount int64
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT COALESCE(sum(amount), 0) FROM "+booksTable(w, "invoice_lines")+
		" WHERE merchant_id = $1 AND customer_id = $2 AND source = 'failed_usage'", w.alpha.MerchantID().UUID(), customer.UUID()).Scan(&amount))
	return amount
}

// failedPositions are what postings charged of each of the customer's grace
// windows, by its key.
func failedPositions(t *testing.T, w *world, customer billing.CustomerID) map[string]int64 {
	t.Helper()
	rows, err := w.pool.Query(t.Context(), "SELECT window_key, charged FROM "+booksTable(w, "failed_usage_totals")+
		" WHERE merchant_id = $1 AND customer_id = $2", w.alpha.MerchantID().UUID(), customer.UUID())
	require.NoError(t, err)
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var key string
		var charged int64
		require.NoError(t, rows.Scan(&key, &charged))
		out[key] += charged
	}
	require.NoError(t, rows.Err())
	return out
}

// hourAndDayGrace forgives 100 of failed usage an hour and 150 a day.
func hourAndDayGrace(w *world) {
	m := cfgMerchant(w.cfg, "alpha")
	m.BillingPolicy = &billing.BillingPolicy{BillingPolicyTerms: billing.BillingPolicyTerms{BadSpendWindows: &[]billing.BudgetWindow{
		{Key: "hourly", WindowSeconds: 3600, Limit: 100, Currency: "USD"}, {Key: "daily", WindowSeconds: 86400, Limit: 150, Currency: "USD"}}}}
	setCfgMerchant(&w.cfg, "alpha", m)
}

// premiumGrace forgives 100 of failed usage an hour, and 250 to a customer
// holding premium.
func premiumGrace(w *world) {
	m := cfgMerchant(w.cfg, "alpha")
	m.BillingPolicy = &billing.BillingPolicy{
		BillingPolicyTerms: billing.BillingPolicyTerms{BadSpendWindows: &[]billing.BudgetWindow{{Key: "hourly", WindowSeconds: 3600, Limit: 100, Currency: "USD"}}},
		Levels: []billing.BillingPolicyLevel{{Entitlement: "premium", BillingPolicyTerms: billing.BillingPolicyTerms{
			BadSpendWindows: &[]billing.BudgetWindow{{Key: "hourly", WindowSeconds: 3600, Limit: 250, Currency: "USD"}}}}}}
	setCfgMerchant(&w.cfg, "alpha", m)
}

// setGrace sets a Vault-configured merchant's grace windows.
func setGrace(t *testing.T, a *authorityWorld, windows ...billing.BudgetWindow) error {
	t.Helper()
	_, err := a.alphaRemote.Merchant().Update(t.Context(), billing.UpdateMerchantConfigurationParams{MerchantSettings: &billing.MerchantSettings{
		BillingPolicy: &billing.BillingPolicy{BillingPolicyTerms: billing.BillingPolicyTerms{BadSpendWindows: &windows}}}})
	return err
}

func TestFailedUsagePosting(t *testing.T) {
	t.Run("OR-J24-S210/a-failed-window-past-its-grace-posts-once-through-a-restore-and-a-replayed-posting", func(t *testing.T) {
		source := newWorld(t, calendarMonths, meteredPolicy)
		usageMeter(t, source.alpha, 1)
		customer := billing.CustomerID(uuid.New())
		// A failure of 400 in an hour whose grace is 100: 300 pending, nothing
		// charged at intake. The reporter is done: its stream closes.
		syncUsage(t, source.alpha, billing.SyncUsageParams{StreamID: newStream(), Close: true, Events: []billing.UsageEvent{failure(customer, "failed", 400)}})
		dollars(t, source.alpha, customer, 300, 0)
		require.Zero(t, failedCharged(t, source, customer))

		// The month's posting charges it once, however often it runs.
		fleet := startFleet(t, source)
		nextMonth(source)
		for range 2 {
			postDays(t, fleet)
			dollars(t, source.alpha, customer, 0, 300)
			require.EqualValues(t, 300, failedCharged(t, source, customer))
			require.Equal(t, map[string]int64{"hourly": 300}, failedPositions(t, source, customer))
		}

		// The book and its usage move: the window comes with what posted of
		// it, and the destination's postings charge nothing again.
		archive := archiveBytes(t, source.alpha)
		target, client := archiveTarget(t, source)
		_, err := importArchive(t.Context(), client, bytes.NewReader(archive))
		require.NoError(t, err)
		dollars(t, client, customer, 0, 300)
		rollUp(t, target)
		targetFleet := startFleet(t, target)
		for range 2 {
			postDays(t, targetFleet)
			dollars(t, client, customer, 0, 300)
			require.EqualValues(t, 300, failedCharged(t, target, customer), "the restored window posts nothing again")
		}
	})

	t.Run("OR-J24-S211/a-failed-events-resend-after-a-lost-answer-charges-nothing-again-once-its-window-posted", func(t *testing.T) {
		w := newWorld(t, calendarMonths, meteredPolicy)
		usageMeter(t, w.alpha, 1)
		customer := billing.CustomerID(uuid.New())
		events := []billing.UsageEvent{failure(customer, "lost-answer", 400)}
		// The first attempt commits and its answer is lost.
		var lost sync.Once
		t.Cleanup(failpoint.Set(func(_ context.Context, site failpoint.Site) error {
			if site.Point == failpoint.Committed && site.Kind == usagestreams.EventsFailpointKind {
				var err error
				lost.Do(func() { err = errors.New("the answer is lost after the commit") })
				return err
			}
			return nil
		}))
		_, err := w.alpha.Usage().Create(t.Context(), billing.CreateUsageEventsParams{Events: events})
		require.Error(t, err)
		dollars(t, w.alpha, customer, 300, 0)

		// The month posts the window before the resend arrives.
		fleet := startFleet(t, w)
		nextMonth(w)
		postDays(t, fleet)
		dollars(t, w.alpha, customer, 0, 300)

		// The resend is answered stored: its window holds it once, and posted.
		out, err := w.alpha.Usage().Create(t.Context(), billing.CreateUsageEventsParams{Events: events})
		require.NoError(t, err)
		require.Empty(t, out.Refused)
		dollars(t, w.alpha, customer, 0, 300)
		postDays(t, fleet)
		dollars(t, w.alpha, customer, 0, 300)
		require.EqualValues(t, 300, failedCharged(t, w, customer), "charged once")
	})

	t.Run("OR-J24-S212/a-view-sees-an-unposted-failed-charge", func(t *testing.T) {
		w := newWorld(t, calendarMonths, meteredPolicy)
		usageMeter(t, w.alpha, 1)
		customer := billing.CustomerID(uuid.New())
		observer := newStream()
		before := balanceView(t, w, observer, customer)

		// The replica counts the failure it committed at once; read again
		// from the store, the same.
		settleUsage(t, w.alpha, newStream(), failure(customer, "failed", 400))
		require.Equal(t, before.Remaining-300, balanceView(t, w, observer, customer).Remaining, "the view counts what the grace leaves")
		time.Sleep(3 * time.Second)
		require.Equal(t, before.Remaining-300, balanceView(t, w, observer, customer).Remaining, "and so does the store")
		dollars(t, w.alpha, customer, 300, 0)

		// Posted, it leaves pending for the balance: the view stays.
		fleet := startFleet(t, w)
		nextMonth(w)
		postDays(t, fleet)
		dollars(t, w.alpha, customer, 0, 300)
		require.Equal(t, before.Remaining-300, balanceView(t, w, observer, customer).Remaining)
	})

	t.Run("OR-J24-S213/a-failure-past-an-hours-grace-and-a-days-is-charged-once", func(t *testing.T) {
		w := newWorld(t, calendarMonths, hourAndDayGrace)
		earlyInMonth(w)
		usageMeter(t, w.alpha, 1)
		customer := billing.CustomerID(uuid.New())
		// 200 at 09:30 and 100 at 10:30 of one day: the first hour holds 100
		// past its grace and the second none; the day holds 150 past its
		// own, of which its hours charged 100. 150 in all, never 250.
		noon := w.clock.Now()
		first, second := failure(customer, "nine-thirty", 200), failure(customer, "ten-thirty", 100)
		first.Timestamp, second.Timestamp = noon.Add(-150*time.Minute), noon.Add(-90*time.Minute)
		settleUsage(t, w.alpha, newStream(), first, second)
		dollars(t, w.alpha, customer, 150, 0)

		fleet := startFleet(t, w)
		nextMonth(w)
		postDays(t, fleet)
		dollars(t, w.alpha, customer, 0, 150)
		require.EqualValues(t, 150, failedCharged(t, w, customer))
		require.Equal(t, map[string]int64{"hourly": 100, "daily": 50}, failedPositions(t, w, customer), "the day charges only what its hours did not")
	})

	t.Run("OR-J24-S214/a-late-failure-in-a-posted-window-posts-only-what-it-adds", func(t *testing.T) {
		w := newWorld(t, calendarMonths, meteredPolicy)
		earlyInMonth(w)
		usageMeter(t, w.alpha, 1)
		customer := billing.CustomerID(uuid.New())
		noon := w.clock.Now()
		early := failure(customer, "eleven-fifteen", 400)
		early.Timestamp = noon.Add(-45 * time.Minute)
		settleUsage(t, w.alpha, newStream(), early)
		fleet := startFleet(t, w)
		nextMonth(w)
		postDays(t, fleet)
		dollars(t, w.alpha, customer, 0, 300)

		// Weeks later a failure of the same hour arrives: the window holds 350
		// past its grace, 300 of it posted.
		late := failure(customer, "eleven-forty-five", 50)
		late.Timestamp = noon.Add(-15 * time.Minute)
		settleUsage(t, w.alpha, newStream(), late)
		dollars(t, w.alpha, customer, 50, 300)
		nextMonth(w)
		postDays(t, fleet)
		dollars(t, w.alpha, customer, 0, 350)
		require.EqualValues(t, 350, failedCharged(t, w, customer))
		require.Equal(t, map[string]int64{"hourly": 350}, failedPositions(t, w, customer))
	})

	t.Run("OR-J24-S220/a-grace-raised-mid-window-charges-the-same-whether-or-not-a-posting-ran-between", func(t *testing.T) {
		charged := func(t *testing.T, postBetween bool) int64 {
			w := newWorld(t, calendarMonths, premiumGrace)
			// 23:30 on a month's last day: the hour ends with the month.
			now := w.clock.Now().UTC()
			at := time.Date(now.Year(), now.Month()+1, 1, 0, 0, 0, 0, time.UTC).Add(-30 * time.Minute)
			if !at.After(now) {
				at = time.Date(now.Year(), now.Month()+2, 1, 0, 0, 0, 0, time.UTC).Add(-30 * time.Minute)
			}
			w.clock.advanceTo(at)
			usageMeter(t, w.alpha, 1)
			customer := billing.CustomerID(uuid.New())
			settleUsage(t, w.alpha, newStream(), failure(customer, "before", 300))
			fleet := startFleet(t, w)
			late := failure(customer, "after", 10)
			late.Timestamp = w.clock.Now().Add(15 * time.Minute)
			if postBetween {
				nextMonth(w)
				postDays(t, fleet)
				require.EqualValues(t, 200, failedCharged(t, w, customer), "the month posts the hour past its grace of 100")
			} else {
				w.clock.Advance(20 * time.Minute)
			}
			// The customer upgrades, then fails again in the same hour: the hour
			// keeps the grace of 100 it counted under; 250 applies from the next.
			holdEntitlement(t, w.alpha, customer, "premium")
			settleUsage(t, w.alpha, newStream(), late)
			nextMonth(w)
			postDays(t, fleet)
			return failedCharged(t, w, customer)
		}
		require.EqualValues(t, 210, charged(t, true), "posted between")
		require.EqualValues(t, 210, charged(t, false), "posted once")
	})

	t.Run("OR-J24-S221/a-billing-policy-whose-grace-windows-do-not-nest-is-refused", func(t *testing.T) {
		a, _ := newPSPWorld(t)
		hourly := billing.BudgetWindow{Key: "hourly", WindowSeconds: 3600, Limit: 100, Currency: "USD"}
		refusal := requireCode(t, setGrace(t, a, hourly, billing.BudgetWindow{Key: "ninety", WindowSeconds: 5400, Limit: 150, Currency: "USD"}), billing.CodeInvalidParam)
		require.Contains(t, refusal.Message, "window_seconds 3600 does not divide 5400")
		// A level naming a key with another length is refused too.
		_, err := a.alphaRemote.Merchant().Update(t.Context(), billing.UpdateMerchantConfigurationParams{MerchantSettings: &billing.MerchantSettings{
			BillingPolicy: &billing.BillingPolicy{BillingPolicyTerms: billing.BillingPolicyTerms{BadSpendWindows: &[]billing.BudgetWindow{hourly}},
				Levels: []billing.BillingPolicyLevel{{Entitlement: "premium", BillingPolicyTerms: billing.BillingPolicyTerms{
					BadSpendWindows: &[]billing.BudgetWindow{{Key: "hourly", WindowSeconds: 7200, Limit: 250, Currency: "USD"}}}}}}}})
		refusal = requireCode(t, err, billing.CodeInvalidParam)
		require.Contains(t, refusal.Message, `key "hourly" has window_seconds 3600 and 7200`)
		// Lengths that nest are taken.
		require.NoError(t, setGrace(t, a, billing.BudgetWindow{Key: "quarter", WindowSeconds: 900, Limit: 50, Currency: "USD"}, hourly,
			billing.BudgetWindow{Key: "daily", WindowSeconds: 86400, Limit: 500, Currency: "USD"}))
	})

	t.Run("OR-J24-S222/a-window-straddling-a-length-edit-is-left-out-of-the-charge-and-raises-an-incident", func(t *testing.T) {
		a, _ := newPSPWorld(t)
		earlyInMonth(a.world)
		usageMeter(t, a.alpha, 1)
		customer := billing.CustomerID(uuid.New())
		noon := a.clock.Now()
		require.NoError(t, setGrace(t, a, billing.BudgetWindow{Key: "hourly", WindowSeconds: 3600, Limit: 100, Currency: "USD"}))
		before := failure(customer, "ten-past-ten", 400)
		before.Timestamp = noon.Add(-110 * time.Minute)
		settleUsage(t, a.alpha, newStream(), before)
		dollars(t, a.alpha, customer, 300, 0)

		// The key now spans 90 minutes: 10:20 counts in the window from 09:00,
		// which overlaps 10:00's hour without holding it. The hour is left out
		// rather than risk charging it twice.
		require.NoError(t, setGrace(t, a, billing.BudgetWindow{Key: "hourly", WindowSeconds: 5400, Limit: 100, Currency: "USD"}))
		after := failure(customer, "twenty-past-ten", 50)
		after.Timestamp = noon.Add(-100 * time.Minute)
		settleUsage(t, a.alpha, newStream(), after)
		dollars(t, a.alpha, customer, 0, 0)

		a.clock.Advance(40 * 24 * time.Hour)
		postDays(t, startFleet(t, a.world))
		dollars(t, a.alpha, customer, 0, 0)
		require.Zero(t, failedCharged(t, a.world, customer), "nothing extra is charged")
		raised := incidentsOf(t, a.alpha, incidents.UsageFailedWindowStraddles, customer.String()+":USD", "")
		require.Len(t, raised, 1)
		require.Equal(t, "300", raised[0].Evidence["uncharged_amount"], "what the hour would have charged")
		windows, ok := raised[0].Evidence["windows"].([]any)
		require.True(t, ok)
		require.Len(t, windows, 1)
		require.Equal(t, "hourly", windows[0].(map[string]any)["window"])
	})
}
