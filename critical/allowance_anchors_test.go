//go:build integration

package critical_test

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/open-rails/openrails/billing"
	"github.com/open-rails/openrails/catalog"
)

// subscriptionWork is a monthly allowance of work units every customer
// holds, tiled from its subscription (none: the calendar's).
const subscriptionWork = `schema_version: 1
meters:
  work: {event_type: work, value_property: units, aggregation: sum}
allowances:
  monthly: {meter: work, amount: "100", usage_period: {interval: "1 month", anchor: subscription}}
`

// monthAfter is midnight of the first of the month after the clock's.
func monthAfter(w *world) time.Time {
	now := w.clock.Now().UTC()
	return time.Date(now.Year(), now.Month()+1, 1, 0, 0, 0, 0, time.UTC)
}

// spendWork consumes units of work of the customer's exactly.
func spendWork(t *testing.T, w *world, customer billing.CustomerID, key string, units int64) {
	t.Helper()
	p := strict(customer, key, "work")
	p.Usage.Properties = billing.UsageProperties{"units": units}
	out, err := invoke[*billing.Consumption](t.Context(), w.alpha, "Consume", key, p)
	require.NoError(t, err)
	require.Nil(t, out.Refusal)
}

// Synced usage counts in the window its instant falls in under the
// anchors in force when it is read, whatever the anchors when it was
// stamped. A subscription's windows start on the allowance's stamp grid
// (eight hours for a month), floored from the subscription's start.
func TestAllowanceAnchors(t *testing.T) {
	t.Run("OR-J23-S125/usage-after-a-subscription-starts-mid-period-counts-in-the-window-its-instant-falls-in", func(t *testing.T) {
		r := newRawMRR(t, "anchor-plan")
		w := r.w
		applyAllowances(t, w.alpha, subscriptionWork)
		customer := billing.CustomerID(r.customer(t))
		first := monthAfter(w)
		second := first.AddDate(0, 1, 0)

		// A spend stores the grant in the calendar month.
		w.clock.advanceTo(first.Add(time.Hour))
		spendWork(t, w, customer, "calendar", 1)
		same(t, map[string]storedBalance{"work": {Key: "monthly", Remaining: 99 * catalog.Unit, WindowStartsAt: first}}, storedBalances(t, w, customer))

		// The customer subscribes on the 20th at 13:47.
		subscribed := first.AddDate(0, 0, 19).Add(13*time.Hour + 47*time.Minute)
		w.clock.advanceTo(subscribed)
		r.insert(t, customer.UUID(), &subscribed, subscribed)

		// Fifty units synced after the calendar month ended count in the
		// window from its end to the subscription's renewal.
		w.clock.advanceTo(second.AddDate(0, 0, 2))
		settleUsage(t, w.alpha, streamMintedAt(w.clock.Now()), workReport(customer, "after-the-month", 50))
		w.clock.advanceTo(second.AddDate(0, 0, 4))
		line := customerAllowance(t, w.alpha, customer, "monthly")
		require.Equal(t, decQty(50*catalog.Unit), line.Used, "the usage counts in the window its instant falls in")
		require.Equal(t, decQty(50*catalog.Unit), line.Remaining)
		same(t, ptr(second), line.WindowStartsAt)
		same(t, ptr(first.AddDate(0, 1, 19).Add(8*time.Hour)), line.ResetsAt, "the renewal at 13:47, floored to the grid")
	})

	t.Run("OR-J23-S126/usage-after-a-subscription-ends-mid-period-counts-in-the-window-its-instant-falls-in", func(t *testing.T) {
		r := newRawMRR(t, "anchor-plan")
		w := r.w
		applyAllowances(t, w.alpha, subscriptionWork)
		customer := billing.CustomerID(r.customer(t))
		first := monthAfter(w)
		second := first.AddDate(0, 1, 0)

		// Subscribed on the 1st at 13:47; a spend stores the grant in the
		// subscription's window, which starts at 08:00 on the grid.
		subscribed := first.Add(13*time.Hour + 47*time.Minute)
		w.clock.advanceTo(subscribed)
		subscription := r.insert(t, customer.UUID(), &subscribed, subscribed)
		w.clock.advanceTo(subscribed.Add(time.Hour))
		spendWork(t, w, customer, "subscribed", 1)
		renewal := second.Add(8 * time.Hour)
		same(t, map[string]storedBalance{"work": {Key: "monthly", Remaining: 99 * catalog.Unit, WindowStartsAt: first.Add(8 * time.Hour)}}, storedBalances(t, w, customer))

		// The subscription ends on the 10th.
		ended := first.AddDate(0, 0, 9)
		w.clock.advanceTo(ended)
		require.NoError(t, r.database.MerchantTx(r.ctx, func(ctx context.Context, tx pgx.Tx) error {
			return r.change(ctx, tx, subscription, ended, "status = 'canceled', cancel_type = 'user', canceled_at = $4, ended_at = $4", ended)
		}))

		// Thirty units on the 15th count in the stored window.
		w.clock.advanceTo(first.AddDate(0, 0, 14))
		settleUsage(t, w.alpha, streamMintedAt(w.clock.Now()), workReport(customer, "before-the-renewal", 30))
		w.clock.advanceTo(first.AddDate(0, 0, 15))
		require.Equal(t, decQty(31*catalog.Unit), customerAllowance(t, w.alpha, customer, "monthly").Used, "the spend and the thirty")

		// Forty units after the stored window ended count in the calendar
		// month's rest, from that end.
		w.clock.advanceTo(second.AddDate(0, 0, 4))
		settleUsage(t, w.alpha, streamMintedAt(w.clock.Now()), workReport(customer, "after-the-renewal", 40))
		w.clock.advanceTo(second.AddDate(0, 0, 5))
		line := customerAllowance(t, w.alpha, customer, "monthly")
		require.Equal(t, decQty(40*catalog.Unit), line.Used, "the usage counts in the window its instant falls in")
		require.Equal(t, decQty(60*catalog.Unit), line.Remaining)
		same(t, ptr(renewal), line.WindowStartsAt)
		same(t, ptr(second.AddDate(0, 1, 0)), line.ResetsAt)
	})
}
