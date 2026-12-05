//go:build integration

package critical_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/internal/engine"
	"github.com/open-rails/openrails/internal/failpoint"
	"github.com/open-rails/openrails/internal/incidents"
	"github.com/open-rails/openrails/internal/merchant"
	"github.com/open-rails/openrails/internal/modules/usagestreams"
	"github.com/open-rails/openrails/internal/retention"
)

// Failed usage is charged at posting from its grace windows in the event
// store: windows that overlap are one family, which charges what its
// windows hold beyond their graces, each failure once, less what postings
// charged of the family. Intake charges nothing, so a resend, a replayed
// posting or a restore never charges a family twice, and pending money
// counts what is not posted yet. No wallet holds dollars: what a posting
// charges is owed on the customer's receivable, uncapped, as metered usage
// is.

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
	return failedChargedOf(t, w, w.alpha.MerchantID(), customer)
}

// failedChargedOf is failedCharged of merchant mid's customer in w, a
// restored merchant's included.
func failedChargedOf(t *testing.T, w *world, mid billing.MerchantID, customer billing.CustomerID) int64 {
	t.Helper()
	var amount int64
	require.NoError(t, w.pool.QueryRow(t.Context(), "SELECT COALESCE(sum(amount), 0) FROM "+booksTable(w, "invoice_lines")+
		" WHERE merchant_id = $1 AND customer_id = $2 AND source = 'failed_usage'", mid.UUID(), customer.UUID()).Scan(&amount))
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

// usageRequests are the requests in a merchant's usage history, and the
// failed ones.
func usageRequests(t *testing.T, w *world, mid billing.MerchantID) (requests, failed int64) {
	t.Helper()
	history, err := engine.Graph(w.engine).Runtime.DB.EventStore().UsageHistory(merchant.WithID(t.Context(), mid), allTime)
	require.NoError(t, err)
	for _, b := range history {
		if b.Meter == "" {
			requests, failed = requests+b.Requests, failed+b.FailedRequests
		}
	}
	return requests, failed
}

// billUsageNow posts the customer's dollar usage now and issues its draft.
func billUsageNow(t *testing.T, w *world, customer billing.CustomerID) {
	t.Helper()
	_, err := engine.Graph(w.engine).Runtime.LedgerService.BillUsageNow(merchant.WithID(t.Context(), w.alpha.MerchantID()), customer.UUID(), "USD", w.clock.Now())
	require.NoError(t, err)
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

// strictGrace forgives 500 of failed usage an hour and 1000 a day, and an
// hour only 100 to a customer holding strict.
func strictGrace(w *world) {
	windows := func(hourly int64) *[]billing.BudgetWindow {
		return &[]billing.BudgetWindow{{Key: "hourly", WindowSeconds: 3600, Limit: hourly, Currency: "USD"}, {Key: "daily", WindowSeconds: 86400, Limit: 1000, Currency: "USD"}}
	}
	m := cfgMerchant(w.cfg, "alpha")
	m.BillingPolicy = &billing.BillingPolicy{BillingPolicyTerms: billing.BillingPolicyTerms{BadSpendWindows: windows(500)},
		Levels: []billing.BillingPolicyLevel{{Entitlement: "strict", BillingPolicyTerms: billing.BillingPolicyTerms{BadSpendWindows: windows(100)}}}}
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
		// Its usage history moves with it.
		mid := source.alpha.MerchantID()
		requests, failed := usageRequests(t, source, mid)
		require.EqualValues(t, 1, failed)
		restoredRequests, restoredFailed := usageRequests(t, target, mid)
		require.Equal(t, [2]int64{requests, failed}, [2]int64{restoredRequests, restoredFailed}, "the restored history counts the failure")
		rollUp(t, target)
		targetFleet := startFleet(t, target)
		for range 2 {
			postDays(t, targetFleet)
			dollars(t, client, customer, 0, 300)
			require.EqualValues(t, 300, failedChargedOf(t, target, mid, customer), "the restored window posts nothing again")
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
		// Failed usage is in dollars, which no wallet holds: the dollar
		// balance's line counts it.
		dollarView := func() billing.ViewAllowance {
			t.Helper()
			return balanceLineOf(t, w, observer, computeView(customer))
		}
		before := dollarView()

		// The replica counts the failure it committed at once; read again
		// from the store, the same.
		settleUsage(t, w.alpha, newStream(), failure(customer, "failed", 400))
		require.Equal(t, before.Remaining-300, dollarView().Remaining, "the view counts what the grace leaves")
		time.Sleep(3 * time.Second)
		require.Equal(t, before.Remaining-300, dollarView().Remaining, "and so does the store")
		dollars(t, w.alpha, customer, 300, 0)

		// Posted, it leaves pending for the balance: the view stays.
		fleet := startFleet(t, w)
		nextMonth(w)
		postDays(t, fleet)
		dollars(t, w.alpha, customer, 0, 300)
		require.Equal(t, before.Remaining-300, dollarView().Remaining)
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
		require.Equal(t, map[string]int64{"daily": 150}, failedPositions(t, w, customer), "the day and its hours are one family, its position on the day")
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

	t.Run("OR-J24-S221/a-billing-policy-whose-grace-windows-do-not-nest-or-outlast-a-pricing-period-is-refused", func(t *testing.T) {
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
		// A window longer than a pricing period can run is refused: postings
		// read a window's failures as long as a period's usage, no longer.
		refusal = requireCode(t, setGrace(t, a, hourly, billing.BudgetWindow{Key: "quarterly", WindowSeconds: 90 * 86400, Limit: 500, Currency: "USD"}), billing.CodeInvalidParam)
		require.Contains(t, refusal.Message, `key "quarterly" has window_seconds 7776000: a grace window is at most 5356800`)
		// Lengths that nest are taken, up to 62 days.
		require.NoError(t, setGrace(t, a, billing.BudgetWindow{Key: "quarter", WindowSeconds: 900, Limit: 50, Currency: "USD"}, hourly,
			billing.BudgetWindow{Key: "daily", WindowSeconds: 86400, Limit: 500, Currency: "USD"}, billing.BudgetWindow{Key: "bimonthly", WindowSeconds: 62 * 86400, Limit: 900, Currency: "USD"}))
	})

	t.Run("OR-J24-S222/a-window-straddling-a-length-edit-is-left-out-of-the-charge-its-shorter-windows-charge-once-and-it-raises-an-incident", func(t *testing.T) {
		a, _ := newPSPWorld(t)
		earlyInMonth(a.world)
		usageMeter(t, a.alpha, 1)
		noon := a.clock.Now()
		at := func(e billing.UsageEvent, before time.Duration) billing.UsageEvent {
			e.Timestamp = noon.Add(-before)
			return e
		}
		hourly := func(seconds int64) billing.BudgetWindow {
			return billing.BudgetWindow{Key: "hourly", WindowSeconds: seconds, Limit: 100, Currency: "USD"}
		}
		quarter := billing.BudgetWindow{Key: "quarter", WindowSeconds: 900, Limit: 10, Currency: "USD"}
		one, two := billing.CustomerID(uuid.New()), billing.CustomerID(uuid.New())
		require.NoError(t, setGrace(t, a, hourly(3600)))
		settleUsage(t, a.alpha, newStream(), at(failure(one, "ten-past-ten", 400), 110*time.Minute))
		dollars(t, a.alpha, one, 300, 0)

		// The key now spans 90 minutes: 10:20 counts in the window from 09:00,
		// which overlaps 10:00's hour without holding it. The hour is left out
		// rather than risk charging it twice.
		require.NoError(t, setGrace(t, a, hourly(5400)))
		settleUsage(t, a.alpha, newStream(), at(failure(one, "twenty-past-ten", 50), 100*time.Minute))
		dollars(t, a.alpha, one, 0, 0)

		// Quarter hours join. The second customer's 10:05 failure holds 390
		// past its quarter hour's grace and 300 past its 90 minutes': 390.
		require.NoError(t, setGrace(t, a, quarter, hourly(5400)))
		settleUsage(t, a.alpha, newStream(), at(failure(two, "five-past-ten", 400), 115*time.Minute))
		dollars(t, a.alpha, two, 390, 0)
		// The key goes back to an hour: its 10:20 failure holds 40 past its
		// quarter hour's grace. The hour from 10:00 is left out, and the
		// quarter hours it holds still lie in the 90 minutes, whose 300 the
		// first already covers: 430 in all, never 730.
		require.NoError(t, setGrace(t, a, quarter, hourly(3600)))
		settleUsage(t, a.alpha, newStream(), at(failure(two, "twenty-past-ten", 50), 100*time.Minute))
		dollars(t, a.alpha, two, 430, 0)

		a.clock.Advance(40 * 24 * time.Hour)
		postDays(t, startFleet(t, a.world))
		dollars(t, a.alpha, one, 0, 0)
		require.Zero(t, failedCharged(t, a.world, one), "nothing extra is charged")
		dollars(t, a.alpha, two, 0, 430)
		require.EqualValues(t, 430, failedCharged(t, a.world, two))
		require.Equal(t, map[string]int64{"hourly": 430}, failedPositions(t, a.world, two), "one family, its position on the window that ends last")
		raised := incidentsOf(t, a.alpha, incidents.UsageFailedWindowStraddles, one.String()+":USD", "")
		require.Len(t, raised, 1)
		require.Equal(t, "300", raised[0].Evidence["uncharged_amount"], "what the hour would have charged")
		windows, ok := raised[0].Evidence["windows"].([]any)
		require.True(t, ok)
		require.Len(t, windows, 1)
		require.Equal(t, "hourly", windows[0].(map[string]any)["window"])
		require.Empty(t, incidentsOf(t, a.alpha, incidents.UsageFailedWindowStraddles, two.String()+":USD", ""), "the left-out hour charges nothing its quarter hours do not")
	})

	t.Run("OR-J24-S234/a-days-charge-is-final-once-its-first-hours-leave-the-read-range", func(t *testing.T) {
		w := newWorld(t, calendarMonths, hourAndDayGrace)
		earlyInMonth(w)
		usageMeter(t, w.alpha, 1)
		customer := billing.CustomerID(uuid.New())
		// S213's day: 150 charged.
		noon := w.clock.Now()
		first, second := failure(customer, "nine-thirty", 200), failure(customer, "ten-thirty", 100)
		first.Timestamp, second.Timestamp = noon.Add(-150*time.Minute), noon.Add(-90*time.Minute)
		settleUsage(t, w.alpha, newStream(), first, second)
		fleet := startFleet(t, w)
		nextMonth(w)
		postDays(t, fleet)
		dollars(t, w.alpha, customer, 0, 150)

		// At noon the read range's length later, postings read the windows
		// that end after the day's noon: the day, not its hours. It is never
		// read as a day whose hours charged nothing: what it charged is final.
		w.clock.advanceTo(noon.Add(retention.UsageReadWindow))
		// A host mints its stream on its own clock: a wall-clock id would be
		// past the replay horizon of a clock this far on.
		settleUsage(t, w.alpha, streamMintedAt(w.clock.Now()), failure(customer, "within-grace", 50))
		dollars(t, w.alpha, customer, 0, 150)
		billUsageNow(t, w, customer)
		dollars(t, w.alpha, customer, 0, 150)
		require.EqualValues(t, 150, failedCharged(t, w, customer))
	})

	t.Run("OR-J24-S235/an-hours-grace-lowered-after-its-day-posted-charges-only-what-the-day-did-not", func(t *testing.T) {
		w := newWorld(t, calendarMonths, strictGrace)
		earlyInMonth(w)
		usageMeter(t, w.alpha, 1)
		customer := billing.CustomerID(uuid.New())
		// 300 in each of the day's first seven hours: within each hour's grace
		// of 500, 1100 past the day's 1000.
		noon := w.clock.Now()
		var events []billing.UsageEvent
		for h := range 7 {
			e := failure(customer, fmt.Sprintf("hour-%d", h), 300)
			e.Timestamp = noon.Add(time.Duration(h-12)*time.Hour + 30*time.Minute)
			events = append(events, e)
		}
		settleUsage(t, w.alpha, newStream(), events...)
		fleet := startFleet(t, w)
		nextMonth(w)
		postDays(t, fleet)
		dollars(t, w.alpha, customer, 0, 1100)

		// Holding strict, an hour forgives 100. One more failure in the
		// seventh hour leaves it 201 past its grace and the day 1101 past its
		// own: the day already charged 1100 of the failures its hours hold, so
		// one more is charged, not 201.
		holdEntitlement(t, w.alpha, customer, "strict")
		late := failure(customer, "hour-6-again", 1)
		late.Timestamp = noon.Add(-6*time.Hour + 45*time.Minute)
		settleUsage(t, w.alpha, newStream(), late)
		dollars(t, w.alpha, customer, 1, 1100)
		nextMonth(w)
		postDays(t, fleet)
		dollars(t, w.alpha, customer, 0, 1101)
		require.EqualValues(t, 1101, failedCharged(t, w, customer))
	})

	t.Run("OR-J24-S236/a-family-of-grace-windows-posts-an-hour-after-its-last-window-ends", func(t *testing.T) {
		w := newWorld(t, calendarMonths, hourAndDayGrace)
		earlyInMonth(w)
		usageMeter(t, w.alpha, 1)
		customer := billing.CustomerID(uuid.New())
		// S213's day: 150 past the hours' grace and its own.
		noon := w.clock.Now()
		first, second := failure(customer, "nine-thirty", 200), failure(customer, "ten-thirty", 100)
		first.Timestamp, second.Timestamp = noon.Add(-150*time.Minute), noon.Add(-90*time.Minute)
		settleUsage(t, w.alpha, newStream(), first, second)
		dollars(t, w.alpha, customer, 150, 0)

		// An hour after the day ends, not at its period's: a family posts while
		// postings still read it whole, however long its period runs. The next
		// day's 200 at 00:30, 100 past its hour's grace, waits for its own.
		fleet := startFleet(t, w)
		w.clock.advanceTo(noon.Add(13*time.Hour + time.Minute))
		next := failure(customer, "next-day", 200)
		next.Timestamp = noon.Add(12*time.Hour + 30*time.Minute)
		settleUsage(t, w.alpha, newStream(), next)
		postDays(t, fleet)
		dollars(t, w.alpha, customer, 100, 150)
		require.Equal(t, map[string]int64{"daily": 150}, failedPositions(t, w, customer))
		w.clock.Advance(24 * time.Hour)
		postDays(t, fleet)
		dollars(t, w.alpha, customer, 0, 250)
		require.Equal(t, map[string]int64{"daily": 250}, failedPositions(t, w, customer))
		// The month's close issues it, and charges nothing again.
		nextMonth(w)
		postDays(t, fleet)
		dollars(t, w.alpha, customer, 0, 250)
		require.EqualValues(t, 250, failedCharged(t, w, customer))
	})

	t.Run("OR-J24-S237/a-family-that-goes-final-before-a-posting-charged-it-raises-an-incident", func(t *testing.T) {
		w := newWorld(t, calendarMonths, meteredPolicy)
		earlyInMonth(w)
		usageMeter(t, w.alpha, 1)
		customer := billing.CustomerID(uuid.New())
		// 400 at 11:15: 300 past the hour's grace.
		failed := failure(customer, "eleven-fifteen", 400)
		failed.Timestamp = w.clock.Now().Add(-45 * time.Minute)
		settleUsage(t, w.alpha, newStream(), failed)
		dollars(t, w.alpha, customer, 300, 0)

		// No posting runs until the read range has passed the hour's start:
		// its charge is final and nothing takes it, so a person is told.
		hour := failed.Timestamp.UTC().Truncate(time.Hour)
		w.clock.advanceTo(hour.Add(retention.UsageReadWindow + 30*time.Minute))
		postDays(t, startFleet(t, w))
		dollars(t, w.alpha, customer, 0, 0)
		require.Zero(t, failedCharged(t, w, customer))
		raised := incidentsOf(t, w.alpha, incidents.UsageFailedFinal, customer.String()+":USD:", "")
		require.Len(t, raised, 1)
		require.Equal(t, "300", raised[0].Evidence["uncharged_amount"], "what the hour charges")
		require.Equal(t, hour.Format(time.RFC3339Nano), raised[0].Evidence["starts_at"])
	})
}
